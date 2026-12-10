package otellog_test

import (
	"context"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/event"
	"go.laravel.com/laraveltest"
	"go.laravel.com/log"
	"go.laravel.com/routing"
	"go.laravel.com/schedule"
	"go.laravel.com/tracing"
	"go.laravel.com/web"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collectorlog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	"google.golang.org/protobuf/proto"

	otellog "github.com/runforyou-ai/laravel-go-otellog"
)

type capturedExport struct {
	headers http.Header
	req     *collectorlog.ExportLogsServiceRequest
}

type mockOTLPReceiver struct {
	server *httptest.Server

	mu      sync.Mutex
	exports []capturedExport
}

func newMockOTLPReceiver(t testing.TB) *mockOTLPReceiver {
	t.Helper()
	rec := &mockOTLPReceiver{}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/default/v1/logs" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req collectorlog.ExportLogsServiceRequest
		if err := proto.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rec.mu.Lock()
		rec.exports = append(rec.exports, capturedExport{
			headers: r.Header.Clone(),
			req:     &req,
		})
		rec.mu.Unlock()

		respBytes, _ := proto.Marshal(&collectorlog.ExportLogsServiceResponse{})
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBytes)
	}))
	t.Cleanup(rec.server.Close)
	return rec
}

func (m *mockOTLPReceiver) allRecords() ([]*logspb.LogRecord, http.Header, map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var records []*logspb.LogRecord
	var firstHeader http.Header
	resAttrs := map[string]string{}
	for _, exp := range m.exports {
		if firstHeader == nil {
			firstHeader = exp.headers
		}
		for _, rl := range exp.req.ResourceLogs {
			for _, kv := range rl.GetResource().GetAttributes() {
				resAttrs[kv.Key] = attrStringValue(kv.Value)
			}
			for _, sl := range rl.ScopeLogs {
				records = append(records, sl.LogRecords...)
			}
		}
	}
	return records, firstHeader, resAttrs
}

func attrStringValue(v *commonpb.AnyValue) string {
	if v == nil {
		return ""
	}
	switch val := v.Value.(type) {
	case *commonpb.AnyValue_StringValue:
		return val.StringValue
	case *commonpb.AnyValue_IntValue:
		return slog.Int64Value(val.IntValue).String()
	case *commonpb.AnyValue_BoolValue:
		if val.BoolValue {
			return "true"
		}
		return "false"
	default:
		return v.String()
	}
}

func collectAttrs(prefix string, kvs []*commonpb.KeyValue, out map[string]string) {
	for _, kv := range kvs {
		key := kv.Key
		if prefix != "" {
			key = prefix + "." + kv.Key
		}
		if kvList := kv.Value.GetKvlistValue(); kvList != nil {
			collectAttrs(key, kvList.Values, out)
			continue
		}
		out[key] = attrStringValue(kv.Value)
	}
}

func logRecordAttrs(rec *logspb.LogRecord) map[string]string {
	out := make(map[string]string, len(rec.Attributes))
	collectAttrs("", rec.Attributes, out)
	return out
}

type protocolID string

type statusCode int

type customStringer struct {
	label string
}

func (s *customStringer) String() string {
	return s.label
}

func newApp(t testing.TB, pkg *otellog.Package, env map[string]string, extra ...laraveltest.Option) (*laraveltest.Client, *slog.Logger) {
	t.Helper()

	baseEnv := map[string]string{
		"APP_NAME":          "demo-app",
		"LOG_CHANNEL":       "stderr",
		"LOG_LEVEL":         "info",
		"OTEL_SDK_DISABLED": "false",
	}
	for k, v := range env {
		baseEnv[k] = v
	}

	opts := []laraveltest.Option{laraveltest.Env(baseEnv)}
	opts = append(opts, extra...)

	tp := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	var appLogger *slog.Logger
	captureOpt := laraveltest.OptionFunc(func(_ testing.TB, options *laravel.Options) {
		prev := options.LogHandler
		options.LogHandler = func(next slog.Handler, env *config.Env) (slog.Handler, error) {
			if prev != nil {
				var err error
				next, err = prev(next, env)
				if err != nil {
					return nil, err
				}
			}
			appLogger = slog.New(next)
			return next, nil
		}
	})
	opts = append(opts, captureOpt)

	client := laraveltest.New(t, laravel.Options{
		Packages:       []laravel.Package{pkg},
		TracerProvider: tp,
		Routes: laravel.Routes{
			Bare: func(route *routing.Router, _ *config.Config) {
				route.Get("/test-log", func(r *web.Request) *web.Response {
					ctx := log.With(r, "tenant", "acme", "model", "gpt-5")
					ctx, span := tracing.Start(ctx, "test.op")
					defer span.End()

					var nilStringer *customStringer
					appLogger.DebugContext(ctx, "debug skipped")
					appLogger.InfoContext(ctx, "gateway relay",
						"provider", "OpenCode",
						"status", statusCode(200),
						"protocol", protocolID("openai.chat_completions"),
						"label", &customStringer{label: "primary"},
						"empty_label", nilStringer,
						slog.Group("meta", "upstream_protocol", protocolID("translate.translate")),
					)
					appLogger.WarnContext(ctx, "slow upstream", "attempts", 2)
					return web.Text("ok")
				})
			},
		},
	}, opts...)
	t.Cleanup(func() { _ = pkg.Shutdown(context.Background()) })
	return client, appLogger
}

func TestExportsStructuredLogsWithTraceContextAndHeaders(t *testing.T) {
	t.Parallel()

	rec := newMockOTLPReceiver(t)
	pkg := otellog.New()
	client, _ := newApp(t, pkg, map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": rec.server.URL + "/api/default",
		"OTEL_EXPORTER_OTLP_HEADERS":  "Authorization=Basic%20dGVzdDp0b2tlbg==,stream-name=omi-router",
		"OTEL_SERVICE_NAME":           "omi-router",
		"OTEL_RESOURCE_ATTRIBUTES":    "deployment.environment.name=production",
	})

	resp := client.Get("/test-log").AssertOK()
	reqID := resp.Header.Get("X-Request-Id")
	if reqID == "" {
		t.Fatal("expected X-Request-Id header")
	}

	if err := pkg.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	// 重复调用 Shutdown 保持幂等。
	if err := pkg.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown failed: %v", err)
	}

	records, headers, resAttrs := rec.allRecords()
	if headers == nil {
		t.Fatal("expected OTLP HTTP export request to mock server")
	}
	if got := headers.Get("Authorization"); got != "Basic dGVzdDp0b2tlbg==" {
		t.Fatalf("Authorization header = %q, want %q", got, "Basic dGVzdDp0b2tlbg==")
	}
	if got := headers.Get("Stream-Name"); got != "omi-router" {
		t.Fatalf("stream-name header = %q, want omi-router", got)
	}
	if resAttrs["service.name"] != "omi-router" || resAttrs["deployment.environment.name"] != "production" {
		t.Fatalf("unexpected resource attributes: %+v", resAttrs)
	}

	var relayRec, warnRec *logspb.LogRecord
	for _, r := range records {
		msg := attrStringValue(r.Body)
		if msg == "debug skipped" {
			t.Fatal("LOG_LEVEL=info should filter out debug logs")
		}
		if msg == "gateway relay" {
			relayRec = r
		}
		if msg == "slow upstream" {
			warnRec = r
		}
	}
	if relayRec == nil || warnRec == nil {
		t.Fatalf("missing expected log records, got %d records", len(records))
	}
	if len(relayRec.TraceId) != 16 || hex.EncodeToString(relayRec.TraceId) == strings.Repeat("0", 32) {
		t.Fatalf("expected non-zero native TraceId on log record, got %x", relayRec.TraceId)
	}
	if len(relayRec.SpanId) != 8 || hex.EncodeToString(relayRec.SpanId) == strings.Repeat("0", 16) {
		t.Fatalf("expected non-zero native SpanId on log record, got %x", relayRec.SpanId)
	}

	attrs := logRecordAttrs(relayRec)
	if attrs["provider"] != "OpenCode" || attrs["status"] != "200" || attrs["protocol"] != "openai.chat_completions" || attrs["meta.upstream_protocol"] != "translate.translate" || attrs["label"] != "primary" || attrs["tenant"] != "acme" || attrs["model"] != "gpt-5" || attrs["request_id"] != reqID {
		t.Fatalf("unexpected log attributes: %+v", attrs)
	}
	if _, hasDupTrace := attrs["trace_id"]; hasDupTrace {
		t.Fatalf("trace_id attribute should not be duplicated alongside native TraceId: %+v", attrs)
	}
	if warnRec.SeverityNumber < logspb.SeverityNumber_SEVERITY_NUMBER_WARN {
		t.Fatalf("expected WARN severity number for slow upstream, got %v", warnRec.SeverityNumber)
	}

	rec2 := newMockOTLPReceiver(t)
	pkg2 := otellog.New()
	client2, logger2 := newApp(t, pkg2, map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": rec2.server.URL + "/api/default",
	})
	logger2.InfoContext(client2.Context(), "scheduled tick finished")
	if err := event.Dispatch(client2.Context(), schedule.TaskFinished{}); err != nil {
		t.Fatalf("dispatch schedule.TaskFinished failed: %v", err)
	}
	recs2, _, _ := rec2.allRecords()
	foundScheduled := false
	for _, r := range recs2 {
		if attrStringValue(r.Body) == "scheduled tick finished" {
			foundScheduled = true
		}
	}
	if !foundScheduled {
		t.Fatal("expected schedule.TaskFinished listener to flush buffered logs without manual Shutdown")
	}
}

func TestPackageLevelOverrideAndDisabledModes(t *testing.T) {
	t.Parallel()

	t.Run("package level override enables debug for caller package", func(t *testing.T) {
		rec := newMockOTLPReceiver(t)
		pkg := otellog.New()
		client, _ := newApp(t, pkg, map[string]string{
			"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT": rec.server.URL + "/api/default/v1/logs",
			"OTEL_EXPORTER_OTLP_LOGS_HEADERS":  "x-custom=ok",
			"LOG_LEVEL":                        "warning,laravel-go-otellog_test=debug",
		})

		client.Get("/test-log").AssertOK()
		if err := pkg.ForceFlush(context.Background()); err != nil {
			t.Fatalf("ForceFlush failed: %v", err)
		}

		records, headers, _ := rec.allRecords()
		if headers.Get("X-Custom") != "ok" {
			t.Fatalf("expected x-custom header, got %+v", headers)
		}
		foundDebug := false
		for _, r := range records {
			if attrStringValue(r.Body) == "debug skipped" {
				foundDebug = true
			}
		}
		if !foundDebug {
			t.Fatal("expected laravel-go-otellog_test=debug override to export debug log")
		}
	})

	t.Run("disabled and empty endpoint skip exporting", func(t *testing.T) {
		for _, env := range []map[string]string{
			{"OTEL_EXPORTER_OTLP_ENDPOINT": "", "OTEL_SDK_DISABLED": "false"},
			{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1/api/default", "OTEL_SDK_DISABLED": "true"},
			{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:1/api/default", "OTEL_LOGS_EXPORTER": "none"},
		} {
			pkg := otellog.New()
			client, _ := newApp(t, pkg, env)
			client.Get("/test-log").AssertOK()
			if err := pkg.Shutdown(context.Background()); err != nil {
				t.Fatalf("Shutdown with disabled config %+v failed: %v", env, err)
			}
		}
	})
}

func TestStartupValidationErrorsAndIdempotentRegister(t *testing.T) {
	t.Parallel()

	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env: config.NewEnv(map[string]string{
			"OTEL_EXPORTER_OTLP_ENDPOINT": "ftp://invalid-scheme",
		}),
		Packages: []laravel.Package{otellog.New()},
	})
	if err == nil || !strings.Contains(err.Error(), "OTEL_EXPORTER_OTLP_ENDPOINT") {
		t.Fatalf("expected invalid endpoint startup error, got %v", err)
	}

	_, err = laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env: config.NewEnv(map[string]string{
			"OTEL_EXPORTER_OTLP_ENDPOINT": "https://logs.example.com/api/default",
			"OTEL_EXPORTER_OTLP_HEADERS":  "malformed-header-without-equals",
		}),
		Packages: []laravel.Package{otellog.New()},
	})
	if err == nil || !strings.Contains(err.Error(), "OTLP headers") {
		t.Fatalf("expected invalid headers startup error, got %v", err)
	}

	rec := newMockOTLPReceiver(t)
	pkg := otellog.New()
	opts := laravel.Options{
		Config: laraveltest.Config(),
		Env: config.NewEnv(map[string]string{
			"OTEL_EXPORTER_OTLP_ENDPOINT": rec.server.URL + "/api/default",
		}),
		Packages: []laravel.Package{pkg},
	}
	app1, err := laravel.New(opts)
	if err != nil {
		t.Fatalf("first laravel.New failed: %v", err)
	}
	_ = app1.Close()

	app2, err := laravel.New(opts)
	if err != nil {
		t.Fatalf("second laravel.New (idempotent Register) failed: %v", err)
	}
	_ = app2.Close()
	if err := pkg.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown after repeated Register failed: %v", err)
	}
}
