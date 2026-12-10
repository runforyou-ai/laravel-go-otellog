// Package otellog 为 Laravel Go 应用提供基于 OpenTelemetry OTLP/HTTP 的结构化日志导出扩展包。
//
// 在 bootstrap/app.go 中安装扩展包：
//
//	laravel.Options{
//		Packages: []laravel.Package{
//			otellog.New(),
//		},
//	}
package otellog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/schedule"
	"go.laravel.com/web"
	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace"
)

const (
	defaultFlushInterval   = 10 * time.Minute
	defaultShutdownTimeout = 5 * time.Second
)

// Config 定义 otellog 扩展包的 OTLP 端点、请求头、服务资源与刷盘选项。
type Config struct {
	Endpoint           string                 // 完整 OTLP HTTP 日志端点 URL；留空时读取 OTEL_EXPORTER_OTLP_LOGS_ENDPOINT 或 OTEL_EXPORTER_OTLP_ENDPOINT+/v1/logs
	Headers            map[string]string      // 附加到 OTLP 日志请求的 HTTP 头，会覆盖环境变量中的同名请求头
	ServiceName        string                 // 上报到日志流的服务名称；留空时依次取 OTEL_SERVICE_NAME、OTEL_RESOURCE_ATTRIBUTES["service.name"] 与 APP_NAME
	ResourceAttributes map[string]string      // 附加到 OTel Resource 的键值对，会覆盖 OTEL_RESOURCE_ATTRIBUTES 中的同名键
	ScopeName          string                 // Instrumentation scope 名称；留空时使用最终生效的服务名称
	Level              slog.Leveler           // 最低上报日志级别；为 nil 时沿用宿主配置中的 LOG_LEVEL 与包级覆盖
	FlushInterval      time.Duration          // 长驻进程后台定期 ForceFlush 的间隔，默认 10m
	ShutdownTimeout    time.Duration          // ForceFlush 与 Shutdown 的默认超时时间，默认 5s
	LoggerProvider     *sdklog.LoggerProvider // 可选外部 LoggerProvider；非空时优先于内置 OTLP HTTP Exporter
}

// DefaultConfig 返回 otellog 扩展包的默认配置。
func DefaultConfig() Config {
	return Config{
		FlushInterval:   defaultFlushInterval,
		ShutdownTimeout: defaultShutdownTimeout,
	}
}

// Validate 校验扩展包显式配置字段取值是否合法。
func (c Config) Validate() error {
	if c.Endpoint != "" {
		if _, err := parseEndpoint(c.Endpoint); err != nil {
			return fmt.Errorf("otellog: Endpoint %w", err)
		}
	}
	if c.FlushInterval <= 0 {
		return fmt.Errorf("otellog: FlushInterval 必须大于 0，实际为 %s", c.FlushInterval)
	}
	if c.ShutdownTimeout <= 0 {
		return fmt.Errorf("otellog: ShutdownTimeout 必须大于 0，实际为 %s", c.ShutdownTimeout)
	}
	return nil
}

// Package 向 Laravel Go 应用注册 OTLP 结构化日志处理器与生命周期刷盘钩子。
type Package struct {
	configure []func(cfg *Config)

	mu              sync.Mutex
	provider        *sdklog.LoggerProvider
	ownsProvider    bool
	shutdownTimeout time.Duration
}

// New 创建 otellog 扩展包实例；可选的 configure 回调会依次覆盖默认配置。
func New(configure ...func(cfg *Config)) *Package {
	return &Package{configure: configure}
}

// Register 读取环境变量与配置并挂载 OTLP 结构化日志处理器。
func (p *Package) Register(app *laravel.Registrar) error {
	cfg := DefaultConfig()
	for _, change := range p.configure {
		if change != nil {
			change(&cfg)
		}
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	env := app.Env()
	appCfg := app.Config()
	resolved, enabled, err := resolveSettings(cfg, env, appCfg)
	if err != nil {
		return err
	}

	// 重复注册前先释放旧内部 LoggerProvider。
	if err := p.resetProvider(); err != nil {
		return err
	}
	p.mu.Lock()
	p.shutdownTimeout = cfg.ShutdownTimeout
	p.mu.Unlock()

	if !enabled {
		return nil
	}

	provider := cfg.LoggerProvider
	ownsProvider := false
	if provider == nil {
		exp, err := otlploghttp.New(context.Background(),
			otlploghttp.WithEndpointURL(resolved.endpoint),
			otlploghttp.WithHeaders(resolved.headers),
		)
		if err != nil {
			return fmt.Errorf("otellog: 构建 OTLP 日志导出器失败: %w", err)
		}
		res := buildResource(resolved.serviceName, resolved.resourceAttrs)
		provider = sdklog.NewLoggerProvider(
			sdklog.WithProcessor(sdklog.NewBatchProcessor(loggedExporter{exp})),
			sdklog.WithResource(res),
		)
		ownsProvider = true
	}

	p.mu.Lock()
	p.provider = provider
	p.ownsProvider = ownsProvider
	p.mu.Unlock()

	otelHandler := otelslog.NewHandler(resolved.scopeName, otelslog.WithLoggerProvider(provider))
	wrappedHandler := levelFilteredHandler{
		inner:     web.LogHandler(otlpRecordAdapter{Handler: otelHandler}),
		base:      resolved.baseLevel,
		overrides: resolved.levelOverrides,
	}

	app.LogHandler(func(next slog.Handler) slog.Handler {
		return slog.NewMultiHandler(next, wrappedHandler)
	})
	app.Ticks(laravel.Tick{
		Name:          "otellog-flush",
		Every:         cfg.FlushInterval,
		RunOnShutdown: true,
		Run:           p.ForceFlush,
	})
	app.Listeners(laravel.Listen(func(ctx context.Context, _ schedule.TaskFinished) error {
		return p.ForceFlush(ctx)
	}))
	return nil
}

// ForceFlush 立即刷出缓冲区内的 OTLP 日志记录。
func (p *Package) ForceFlush(ctx context.Context) error {
	p.mu.Lock()
	provider := p.provider
	timeout := cmp.Or(p.shutdownTimeout, defaultShutdownTimeout)
	p.mu.Unlock()

	if provider == nil {
		return nil
	}
	flushCtx, cancel := withTimeoutIfNone(ctx, timeout)
	defer cancel()
	return provider.ForceFlush(flushCtx)
}

// Shutdown 刷盘并关闭内部创建的 LoggerProvider，外部注入的 LoggerProvider 由调用方自行关闭。
func (p *Package) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	provider := p.provider
	owns := p.ownsProvider
	timeout := cmp.Or(p.shutdownTimeout, defaultShutdownTimeout)
	p.provider = nil
	p.ownsProvider = false
	p.mu.Unlock()

	if provider == nil {
		return nil
	}
	stopCtx, cancel := withTimeoutIfNone(ctx, timeout)
	defer cancel()
	if owns {
		return provider.Shutdown(stopCtx)
	}
	return provider.ForceFlush(stopCtx)
}

func (p *Package) resetProvider() error {
	p.mu.Lock()
	provider := p.provider
	owns := p.ownsProvider
	timeout := cmp.Or(p.shutdownTimeout, defaultShutdownTimeout)
	p.provider = nil
	p.ownsProvider = false
	p.mu.Unlock()

	if provider == nil || !owns {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return provider.Shutdown(ctx)
}

type resolvedSettings struct {
	endpoint       string
	headers        map[string]string
	serviceName    string
	scopeName      string
	resourceAttrs  map[string]string
	baseLevel      slog.Leveler
	levelOverrides map[string]slog.Level
}

func resolveSettings(cfg Config, env *config.Env, appCfg *config.Config) (resolvedSettings, bool, error) {
	if env.Bool("OTEL_SDK_DISABLED", false) || strings.EqualFold(env.String("OTEL_LOGS_EXPORTER", "otlp"), "none") {
		return resolvedSettings{}, false, env.Err()
	}

	endpoint := cfg.Endpoint
	if endpoint == "" {
		if raw := strings.TrimSpace(env.String("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")); raw != "" {
			parsed, err := parseEndpoint(raw)
			if err != nil {
				return resolvedSettings{}, false, fmt.Errorf("otellog: OTEL_EXPORTER_OTLP_LOGS_ENDPOINT %w", err)
			}
			endpoint = parsed
		} else if base := strings.TrimSpace(env.String("OTEL_EXPORTER_OTLP_ENDPOINT", "")); base != "" {
			parsed, err := parseEndpoint(base)
			if err != nil {
				return resolvedSettings{}, false, fmt.Errorf("otellog: OTEL_EXPORTER_OTLP_ENDPOINT %w", err)
			}
			endpoint = strings.TrimRight(parsed, "/") + "/v1/logs"
		}
	}

	if err := env.Err(); err != nil {
		return resolvedSettings{}, false, err
	}
	if endpoint == "" && cfg.LoggerProvider == nil {
		return resolvedSettings{}, false, nil
	}

	headers := map[string]string{}
	for _, rawHeaders := range []string{
		env.String("OTEL_EXPORTER_OTLP_HEADERS", ""),
		env.String("OTEL_EXPORTER_OTLP_LOGS_HEADERS", ""),
	} {
		parsed, err := parseKeyValues(rawHeaders)
		if err != nil {
			return resolvedSettings{}, false, fmt.Errorf("otellog: OTLP headers %w", err)
		}
		for k, v := range parsed {
			headers[k] = v
		}
	}
	for k, v := range cfg.Headers {
		headers[k] = v
	}

	resAttrs, err := parseKeyValues(env.String("OTEL_RESOURCE_ATTRIBUTES", ""))
	if err != nil {
		return resolvedSettings{}, false, fmt.Errorf("otellog: OTEL_RESOURCE_ATTRIBUTES %w", err)
	}
	if resAttrs == nil {
		resAttrs = map[string]string{}
	}
	for k, v := range cfg.ResourceAttributes {
		resAttrs[k] = v
	}
	if err := env.Err(); err != nil {
		return resolvedSettings{}, false, err
	}

	serviceName := cmp.Or(
		cfg.ServiceName,
		strings.TrimSpace(env.String("OTEL_SERVICE_NAME", "")),
		resAttrs["service.name"],
		appCfg.App.Name,
	)
	scopeName := cmp.Or(cfg.ScopeName, serviceName, "otellog")

	var baseLevel slog.Leveler = appCfg.Log.Level
	var overrides map[string]slog.Level
	if cfg.Level != nil {
		baseLevel = cfg.Level
	} else if len(appCfg.Log.Levels) > 0 {
		overrides = appCfg.Log.Levels
	}

	return resolvedSettings{
		endpoint:       endpoint,
		headers:        headers,
		serviceName:    serviceName,
		scopeName:      scopeName,
		resourceAttrs:  resAttrs,
		baseLevel:      baseLevel,
		levelOverrides: overrides,
	}, true, nil
}

func buildResource(serviceName string, attrsMap map[string]string) *resource.Resource {
	var attrs []attribute.KeyValue
	for key, val := range attrsMap {
		attrs = append(attrs, attribute.String(key, val))
	}
	if serviceName != "" {
		attrs = append(attrs, attribute.String("service.name", serviceName))
	}
	custom := resource.NewSchemaless(attrs...)
	merged, err := resource.Merge(resource.Default(), custom)
	if err != nil {
		return custom
	}
	return merged
}

func parseEndpoint(value string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(value))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", errors.New("必须是有效的 http 或 https URL")
	}
	return strings.TrimSpace(value), nil
}

func parseKeyValues(value string) (map[string]string, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	pairs := map[string]string{}
	for pair := range strings.SplitSeq(value, ",") {
		if strings.TrimSpace(pair) == "" {
			continue
		}
		key, raw, ok := strings.Cut(pair, "=")
		decoded, err := url.PathUnescape(strings.TrimSpace(raw))
		if key = strings.TrimSpace(key); !ok || key == "" || err != nil {
			return nil, errors.New("格式必须为逗号分隔的 key=value 列表")
		}
		pairs[key] = decoded
	}
	return pairs, nil
}

func withTimeoutIfNone(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, timeout)
}

// loggedExporter 将导出错误直接写入 stderr，避免写回 slog 触发循环导出。
type loggedExporter struct {
	sdklog.Exporter
}

func (e loggedExporter) Export(ctx context.Context, records []sdklog.Record) error {
	if err := e.Exporter.Export(ctx, records); err != nil {
		fmt.Fprintf(os.Stderr, "otellog: 导出 %d 条日志失败: %v\n", len(records), err)
	}
	return nil
}

// levelFilteredHandler 按全局与包级日志级别过滤上报到 OTLP 的记录。
type levelFilteredHandler struct {
	inner     slog.Handler
	base      slog.Leveler
	overrides map[string]slog.Level
}

func (h levelFilteredHandler) Enabled(ctx context.Context, level slog.Level) bool {
	minLvl := h.base.Level()
	for _, lvl := range h.overrides {
		minLvl = min(minLvl, lvl)
	}
	return level >= minLvl && h.inner.Enabled(ctx, level)
}

func (h levelFilteredHandler) Handle(ctx context.Context, record slog.Record) error {
	need := h.base.Level()
	if len(h.overrides) > 0 {
		need = packageLevel(record.PC, h.base, h.overrides)
	}
	if record.Level < need {
		return nil
	}
	return h.inner.Handle(ctx, record)
}

func (h levelFilteredHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return levelFilteredHandler{
		inner:     h.inner.WithAttrs(attrs),
		base:      h.base,
		overrides: h.overrides,
	}
}

func (h levelFilteredHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return levelFilteredHandler{
		inner:     h.inner.WithGroup(name),
		base:      h.base,
		overrides: h.overrides,
	}
}

func packageLevel(pc uintptr, base slog.Leveler, overrides map[string]slog.Level) slog.Level {
	pkg := callerPackage(pc)
	if pkg == "" {
		return base.Level()
	}
	if lvl, ok := overrides[pkg]; ok {
		return lvl
	}
	need, longest := base.Level(), 0
	for pattern, lvl := range overrides {
		if len(pattern) > longest && strings.HasSuffix(pkg, "/"+pattern) {
			need, longest = lvl, len(pattern)
		}
	}
	return need
}

func callerPackage(pc uintptr) string {
	if pc == 0 {
		return ""
	}
	frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
	if frame.Function == "" {
		return ""
	}
	idx := strings.LastIndexByte(frame.Function, '/')
	prefix, name := "", frame.Function
	if idx >= 0 {
		prefix = frame.Function[:idx+1]
		name = frame.Function[idx+1:]
	}
	pkgPart, _, _ := strings.Cut(name, ".")
	return prefix + pkgPart
}

// otlpRecordAdapter 在存在有效 Trace 上下文时移除冗余字符串 trace_id/span_id 属性，并将自定义基础类型与 fmt.Stringer 归一化为 OTLP 原生标量。
type otlpRecordAdapter struct {
	slog.Handler
}

func (h otlpRecordAdapter) Handle(ctx context.Context, record slog.Record) error {
	hasValidSpan := trace.SpanContextFromContext(ctx).IsValid()
	cleaned := slog.NewRecord(record.Time, record.Level, record.Message, record.PC)
	record.Attrs(func(attr slog.Attr) bool {
		if hasValidSpan && (attr.Key == "trace_id" || attr.Key == "span_id") {
			return true
		}
		cleaned.AddAttrs(normalizeAttr(attr))
		return true
	})
	return h.Handler.Handle(ctx, cleaned)
}

func (h otlpRecordAdapter) WithAttrs(attrs []slog.Attr) slog.Handler {
	normalized := make([]slog.Attr, len(attrs))
	for i, attr := range attrs {
		normalized[i] = normalizeAttr(attr)
	}
	return otlpRecordAdapter{Handler: h.Handler.WithAttrs(normalized)}
}

func (h otlpRecordAdapter) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return otlpRecordAdapter{Handler: h.Handler.WithGroup(name)}
}

func normalizeAttr(attr slog.Attr) slog.Attr {
	val := attr.Value.Resolve()
	switch val.Kind() {
	case slog.KindGroup:
		group := val.Group()
		normalized := make([]slog.Attr, len(group))
		for i, sub := range group {
			normalized[i] = normalizeAttr(sub)
		}
		return slog.GroupAttrs(attr.Key, normalized...)
	case slog.KindAny:
		return slog.Attr{Key: attr.Key, Value: normalizeAny(val.Any())}
	default:
		if val.Kind() != attr.Value.Kind() {
			return slog.Attr{Key: attr.Key, Value: val}
		}
		return attr
	}
}

func normalizeAny(raw any) slog.Value {
	if raw == nil {
		return slog.AnyValue(nil)
	}
	switch raw.(type) {
	case bool, string, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, uintptr, float32, float64, time.Duration, time.Time, []byte, error:
		return slog.AnyValue(raw)
	}

	rv := reflect.ValueOf(raw)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Slice, reflect.Map, reflect.Func, reflect.Chan:
		if rv.IsNil() {
			return slog.AnyValue(nil)
		}
	}
	if s, ok := raw.(fmt.Stringer); ok {
		return slog.StringValue(s.String())
	}
	switch rv.Kind() {
	case reflect.String:
		return slog.StringValue(rv.String())
	case reflect.Bool:
		return slog.BoolValue(rv.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return slog.Int64Value(rv.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return slog.Uint64Value(rv.Uint())
	case reflect.Float32, reflect.Float64:
		return slog.Float64Value(rv.Float())
	default:
		return slog.AnyValue(raw)
	}
}
