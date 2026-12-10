# laravel-go-otellog

基于 [Laravel for Go](https://go.laravel.com) 的 OpenTelemetry OTLP/HTTP 结构化日志扩展包：复用标准 `OTEL_*` 环境变量，在保留原有 `stderr` 等日志通道的同时，将带 `request_id`、`trace_id`、`span_id` 与业务上下文的结构化日志直推至 OpenObserve、Grafana Loki 或任意 OTLP Logs 接收端。

## 特性

- **与框架 Tracing 完全对称**：自动读取 `OTEL_EXPORTER_OTLP_ENDPOINT`（自动追加 `/v1/logs`）、`OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`、`OTEL_EXPORTER_OTLP_HEADERS`、`OTEL_EXPORTER_OTLP_LOGS_HEADERS` 与 `OTEL_SERVICE_NAME`，无需为日志单独配置宿主机采集规则。
- **完整保留上下文与链路关联**：通过 `web.LogHandler` 与 `otelslog` 桥接，每条日志自动携带 `request_id`、命令/任务标签、`log.With(...)` 上下文属性，并将活跃 OpenTelemetry Span 的原生 `TraceId` / `SpanId` 写入 OTLP `LogRecord`。
- **尊重 `LOG_LEVEL` 与测试静默约定**：默认遵循宿主 `LOG_LEVEL` 及包级覆盖规则（如 `info,gateway=debug`）；当 `OTEL_SDK_DISABLED=true`、`OTEL_LOGS_EXPORTER=none` 或未配置端点时自动跳过，测试与本地开发零外发、零阻塞。
- **全生命周期安全刷盘**：内置优雅停机 `Tick`（`RunOnShutdown`）与 `otellog.Run` 入口，长驻 Web、队列 Worker 与 `schedule:run` 等短命命令退出前均自动刷盘并关闭连接。

## 安装与接入

```shell
go get github.com/runforyou-ai/laravel-go-otellog
```

在 `bootstrap/app.go` 注册扩展包：

```go
package bootstrap

import (
	otellog "github.com/runforyou-ai/laravel-go-otellog"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			otellog.New(),
		},
	}
}
```

在 `main.go` 中使用 `otellog.Run`（除 `serve` 优雅停机自动刷盘外，同样覆盖 `schedule:run`、`migrate` 等短命 CLI 命令）：

```go
package main

import (
	otellog "github.com/runforyou-ai/laravel-go-otellog"

	"app/bootstrap"
)

func main() {
	otellog.Run(bootstrap.Options())
}
```

## 环境变量

| 变量 | 说明 | 默认值 |
| :--- | :--- | :--- |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | OTLP HTTP 根地址，自动拼 `/v1/logs` | 空（未配置则关闭） |
| `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT` | 完整 OTLP Logs 接收地址，优先级高于前者 | 空 |
| `OTEL_EXPORTER_OTLP_HEADERS` | 通用 OTLP HTTP 请求头（如 OpenObserve `Authorization` 与 `stream-name`） | 空 |
| `OTEL_EXPORTER_OTLP_LOGS_HEADERS` | 仅针对 Logs 的附加请求头，覆盖前者同名键 | 空 |
| `OTEL_SERVICE_NAME` | 上报的服务名资源属性 | `APP_NAME` |
| `OTEL_RESOURCE_ATTRIBUTES` | 附加 Resource 键值对（如 `deployment.environment.name=production`） | 空 |
| `OTEL_SDK_DISABLED` | 设为 `true` 时关闭 OTLP 日志导出 | `false` |
| `OTEL_LOGS_EXPORTER` | 设为 `none` 时关闭 OTLP 日志导出 | `otlp` |

### OpenObserve 生产配置示例

```ini
LOG_CHANNEL=stderr
LOG_LEVEL=info

OTEL_EXPORTER_OTLP_ENDPOINT=https://openobserve.example.com/api/default
OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic%20<base64(user:password)>,stream-name=my-app
OTEL_SERVICE_NAME=my-app
```
