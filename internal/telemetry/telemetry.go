// Package telemetry exports ontzi's metrics and logs over OTLP/HTTP to the
// host's collector (for example an OpenTelemetry Collector); alerting lives there, not in
// ontzi. Logs still go to the journal too, so the service stays debuggable
// when the collector is down.
package telemetry

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// Name is the OTel service.name and instrumentation scope.
const Name = "ontzi"

// Snapshot is what the gauges report; Collect fills it on every export.
type Snapshot struct {
	ByState          map[string]int
	AllocatedMiB     int64
	PoolMiB          int64
	BackupsAvailable int
	BackupBytes      int64
}

// Telemetry owns the OTLP providers and the instruments ontzi records.
type Telemetry struct {
	mp     *sdkmetric.MeterProvider
	lp     *sdklog.LoggerProvider
	alerts metric.Int64Counter
	// Handler is the slog handler that ships records over OTLP.
	Handler slog.Handler
}

// New connects to baseURL (http://host:4318; /v1/metrics and /v1/logs are
// appended, a trailing slash is trimmed) and reads the gauges from
// collect every interval. It does not dial until the first export, so a
// collector that is down only costs failed exports, never startup.
func New(ctx context.Context, baseURL, version, hostName string, interval time.Duration, collect func(context.Context) (Snapshot, error)) (*Telemetry, error) {
	endpoint := strings.TrimRight(baseURL, "/")
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Path != "" {
		return nil, errors.New("telemetry: otlp.base_url must be http(s)://host:port")
	}
	res := resource.NewSchemaless(semconv.ServiceName(Name), semconv.ServiceVersion(version), semconv.HostName(hostName))
	mexp, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(endpoint+"/v1/metrics"))
	if err != nil {
		return nil, err
	}
	lexp, err := otlploghttp.New(ctx, otlploghttp.WithEndpointURL(endpoint+"/v1/logs"))
	if err != nil {
		return nil, err
	}
	t := &Telemetry{
		mp: sdkmetric.NewMeterProvider(sdkmetric.WithResource(res),
			sdkmetric.WithReader(sdkmetric.NewPeriodicReader(mexp, sdkmetric.WithInterval(interval)))),
		lp: sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithProcessor(sdklog.NewBatchProcessor(lexp))),
	}
	t.Handler = otelslog.NewHandler(Name, otelslog.WithLoggerProvider(t.lp))
	if err := t.instruments(collect); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *Telemetry) instruments(collect func(context.Context) (Snapshot, error)) error {
	m := t.mp.Meter(Name)
	var err error
	if t.alerts, err = m.Int64Counter("ontzi.alerts", metric.WithDescription("operator alerts raised, by title")); err != nil {
		return err
	}
	containers, err := m.Int64ObservableGauge("ontzi.containers", metric.WithDescription("containers by state (destroyed excluded)"))
	if err != nil {
		return err
	}
	alloc, err := m.Int64ObservableGauge("ontzi.memory.allocated", metric.WithUnit("MiBy"), metric.WithDescription("memory allocated to live VMs"))
	if err != nil {
		return err
	}
	pool, err := m.Int64ObservableGauge("ontzi.memory.pool", metric.WithUnit("MiBy"), metric.WithDescription("memory pool size"))
	if err != nil {
		return err
	}
	backups, err := m.Int64ObservableGauge("ontzi.backups.available", metric.WithDescription("backups that can be restored"))
	if err != nil {
		return err
	}
	backupBytes, err := m.Int64ObservableGauge("ontzi.backups.size", metric.WithUnit("By"), metric.WithDescription("bytes held by available backups"))
	if err != nil {
		return err
	}
	_, err = m.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		s, err := collect(ctx)
		if err != nil {
			return err
		}
		for _, st := range []string{"provisioning", "running", "stopping", "stopped"} {
			o.ObserveInt64(containers, int64(s.ByState[st]), metric.WithAttributes(attribute.String("state", st)))
		}
		o.ObserveInt64(alloc, s.AllocatedMiB)
		o.ObserveInt64(pool, s.PoolMiB)
		o.ObserveInt64(backups, int64(s.BackupsAvailable))
		o.ObserveInt64(backupBytes, s.BackupBytes)
		return nil
	}, containers, alloc, pool, backups, backupBytes)
	return err
}

// Seed adds zero for each alert title, so every series exists from startup
// and the first real alert is an increase rather than a lone first sample.
func (t *Telemetry) Seed(ctx context.Context, titles []string) {
	for _, title := range titles {
		t.alerts.Add(ctx, 0, metric.WithAttributes(attribute.String("title", title)))
	}
}

// Alert counts one operator alert; title is a fixed string per alert kind.
func (t *Telemetry) Alert(ctx context.Context, title string) {
	t.alerts.Add(ctx, 1, metric.WithAttributes(attribute.String("title", title)))
}

// Shutdown flushes both providers.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	return errors.Join(t.mp.Shutdown(ctx), t.lp.Shutdown(ctx))
}

// Tee sends every record to both handlers.
type Tee []slog.Handler

func (h Tee) Enabled(ctx context.Context, l slog.Level) bool {
	for _, x := range h {
		if x.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (h Tee) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, x := range h {
		if x.Enabled(ctx, r.Level) {
			errs = append(errs, x.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (h Tee) WithAttrs(as []slog.Attr) slog.Handler {
	out := make(Tee, len(h))
	for i, x := range h {
		out[i] = x.WithAttrs(as)
	}
	return out
}

func (h Tee) WithGroup(name string) slog.Handler {
	out := make(Tee, len(h))
	for i, x := range h {
		out[i] = x.WithGroup(name)
	}
	return out
}
