package o11y

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"hanzo.ai/kv"
)

type metricsState struct {
	registrations []metric.Registration
	closed        bool
	mutex         sync.Mutex
}

// InstrumentMetrics starts reporting OpenTelemetry Metrics.
//
// Based on https://github.com/open-telemetry/semantic-conventions/blob/main/docs/database/database-metrics.md
func InstrumentMetrics(rdb kv.UniversalClient, opts ...MetricsOption) error {
	baseOpts := make([]baseOption, len(opts))
	for i, opt := range opts {
		baseOpts[i] = opt
	}
	conf := newConfig(baseOpts...)

	if conf.meter == nil {
		conf.meter = conf.mp.Meter(
			instrumName,
			metric.WithInstrumentationVersion("semver:"+kv.Version()),
		)
	}

	var state *metricsState
	if conf.closeChan != nil {
		state = &metricsState{
			registrations: make([]metric.Registration, 0),
			closed:        false,
			mutex:         sync.Mutex{},
		}

		go func() {
			<-conf.closeChan

			state.mutex.Lock()
			state.closed = true

			for _, registration := range state.registrations {
				if err := registration.Unregister(); err != nil {
					otel.Handle(err)
				}
			}
			state.mutex.Unlock()
		}()
	}

	switch rdb := rdb.(type) {
	case *kv.Client:
		return registerClient(rdb, conf, state)
	case *kv.ClusterClient:
		rdb.OnNewNode(func(rdb *kv.Client) {
			if err := registerClient(rdb, conf, state); err != nil {
				otel.Handle(err)
			}
		})
		return nil
	case *kv.Ring:
		rdb.OnNewNode(func(rdb *kv.Client) {
			if err := registerClient(rdb, conf, state); err != nil {
				otel.Handle(err)
			}
		})
		return nil
	default:
		return fmt.Errorf("o11y: %T not supported", rdb)
	}
}

func registerClient(rdb *kv.Client, conf *config, state *metricsState) error {
	if state != nil {
		state.mutex.Lock()
		defer state.mutex.Unlock()

		if state.closed {
			return nil
		}
	}

	if conf.poolName == "" {
		opt := rdb.Options()
		conf.poolName = opt.Addr
	}
	conf.attrs = append(conf.attrs, attribute.String("pool.name", conf.poolName))

	registration, err := reportPoolStats(rdb, conf)
	if err != nil {
		return err
	}

	if state != nil {
		state.registrations = append(state.registrations, registration)
	}

	if err := addMetricsHook(rdb, conf); err != nil {
		return err
	}
	return nil
}

func poolStatsAttrs(conf *config) (poolAttrs, idleAttrs, usedAttrs attribute.Set) {
	poolAttrs = attribute.NewSet(conf.attrs...)
	idleAttrs = attribute.NewSet(append(poolAttrs.ToSlice(), attribute.String("state", "idle"))...)
	usedAttrs = attribute.NewSet(append(poolAttrs.ToSlice(), attribute.String("state", "used"))...)
	return
}

func reportPoolStats(rdb *kv.Client, conf *config) (metric.Registration, error) {
	poolAttrs, idleAttrs, usedAttrs := poolStatsAttrs(conf)

	idleMax, err := conf.meter.Int64ObservableUpDownCounter(
		"db.client.connections.idle.max",
		metric.WithDescription("The maximum number of idle open connections allowed"),
	)
	if err != nil {
		return nil, err
	}

	idleMin, err := conf.meter.Int64ObservableUpDownCounter(
		"db.client.connections.idle.min",
		metric.WithDescription("The minimum number of idle open connections allowed"),
	)
	if err != nil {
		return nil, err
	}

	connsMax, err := conf.meter.Int64ObservableUpDownCounter(
		"db.client.connections.max",
		metric.WithDescription("The maximum number of open connections allowed"),
	)
	if err != nil {
		return nil, err
	}

	usage, err := conf.meter.Int64ObservableUpDownCounter(
		"db.client.connections.usage",
		metric.WithDescription("The number of connections that are currently in state described by the state attribute"),
	)
	if err != nil {
		return nil, err
	}

	waits, err := conf.meter.Int64ObservableUpDownCounter(
		"db.client.connections.waits",
		metric.WithDescription("The number of times a connection was waited for"),
	)
	if err != nil {
		return nil, err
	}

	waitsDuration, err := conf.meter.Int64ObservableUpDownCounter(
		"db.client.connections.waits_duration",
		metric.WithDescription("The total time spent for waiting a connection in nanoseconds"),
		metric.WithUnit("ns"),
	)
	if err != nil {
		return nil, err
	}

	timeouts, err := conf.meter.Int64ObservableUpDownCounter(
		"db.client.connections.timeouts",
		metric.WithDescription("The number of connection timeouts that have occurred trying to obtain a connection from the pool"),
	)
	if err != nil {
		return nil, err
	}

	hits, err := conf.meter.Int64ObservableUpDownCounter(
		"db.client.connections.hits",
		metric.WithDescription("The number of times free connection was found in the pool"),
	)
	if err != nil {
		return nil, err
	}

	misses, err := conf.meter.Int64ObservableUpDownCounter(
		"db.client.connections.misses",
		metric.WithDescription("The number of times free connection was not found in the pool"),
	)
	if err != nil {
		return nil, err
	}

	kvConf := rdb.Options()
	return conf.meter.RegisterCallback(
		func(ctx context.Context, o metric.Observer) error {
			stats := rdb.PoolStats()

			o.ObserveInt64(idleMax, int64(kvConf.MaxIdleConns), metric.WithAttributeSet(poolAttrs))
			o.ObserveInt64(idleMin, int64(kvConf.MinIdleConns), metric.WithAttributeSet(poolAttrs))
			o.ObserveInt64(connsMax, int64(kvConf.PoolSize), metric.WithAttributeSet(poolAttrs))

			o.ObserveInt64(usage, int64(stats.IdleConns), metric.WithAttributeSet(idleAttrs))
			o.ObserveInt64(usage, int64(stats.TotalConns-stats.IdleConns), metric.WithAttributeSet(usedAttrs))

			o.ObserveInt64(waits, int64(stats.WaitCount), metric.WithAttributeSet(poolAttrs))
			o.ObserveInt64(waitsDuration, stats.WaitDurationNs, metric.WithAttributeSet(poolAttrs))

			o.ObserveInt64(timeouts, int64(stats.Timeouts), metric.WithAttributeSet(poolAttrs))
			o.ObserveInt64(hits, int64(stats.Hits), metric.WithAttributeSet(poolAttrs))
			o.ObserveInt64(misses, int64(stats.Misses), metric.WithAttributeSet(poolAttrs))
			return nil
		},
		idleMax,
		idleMin,
		connsMax,
		usage,
		waits,
		waitsDuration,
		timeouts,
		hits,
		misses,
	)
}

func addMetricsHook(rdb *kv.Client, conf *config) error {
	createTime, err := conf.meter.Float64Histogram(
		"db.client.connections.create_time",
		metric.WithDescription("The time it took to create a new connection."),
		metric.WithUnit("ms"),
	)
	if err != nil {
		return err
	}

	useTime, err := conf.meter.Float64Histogram(
		"db.client.connections.use_time",
		metric.WithDescription("The time between borrowing a connection and returning it to the pool."),
		metric.WithUnit("ms"),
	)
	if err != nil {
		return err
	}

	rdb.AddHook(newMetricsHook(createTime, useTime, conf.attrs))
	return nil
}

type metricOutcome int

const (
	outcomeOK metricOutcome = iota
	outcomeNil
	outcomeCanceled
	outcomeTimeout
	outcomeOtherErr
	outcomeCount
)

func classifyOutcome(err error) metricOutcome {
	switch {
	case err == nil:
		return outcomeOK
	case err == kv.Nil:
		return outcomeNil
	case errors.Is(err, context.Canceled):
		return outcomeCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return outcomeTimeout
	default:
		return outcomeOtherErr
	}
}

func buildOutcomeRecordOpts(base []attribute.KeyValue, extra ...attribute.KeyValue) [outcomeCount]metric.RecordOption {
	outcomeAttrs := [outcomeCount][2]attribute.KeyValue{
		outcomeOK:       {attribute.String("status", "ok"), attribute.String("error_type", "none")},
		outcomeNil:      {attribute.String("status", "nil"), attribute.String("error_type", "other")},
		outcomeCanceled: {attribute.String("status", "error"), attribute.String("error_type", "context_canceled")},
		outcomeTimeout:  {attribute.String("status", "error"), attribute.String("error_type", "context_timeout")},
		outcomeOtherErr: {attribute.String("status", "error"), attribute.String("error_type", "other")},
	}
	var opts [outcomeCount]metric.RecordOption
	buf := make([]attribute.KeyValue, 0, len(base)+len(extra)+2)
	for i := range outcomeAttrs {
		buf = append(buf[:0], base...)
		buf = append(buf, extra...)
		buf = append(buf, outcomeAttrs[i][0], outcomeAttrs[i][1])
		opts[i] = metric.WithAttributeSet(attribute.NewSet(buf...))
	}
	return opts
}

func newMetricsHook(
	createTime metric.Float64Histogram,
	useTime metric.Float64Histogram,
	attrs []attribute.KeyValue,
) *metricsHook {
	return &metricsHook{
		createTime: createTime,
		useTime:    useTime,
		attrs:      attrs,
		dialOpts:   buildOutcomeRecordOpts(attrs),
		cmdOpts:    buildOutcomeRecordOpts(attrs, attribute.String("type", "command")),
		pipeOpts:   buildOutcomeRecordOpts(attrs, attribute.String("type", "pipeline")),
	}
}

type metricsHook struct {
	createTime metric.Float64Histogram
	useTime    metric.Float64Histogram
	attrs      []attribute.KeyValue
	dialOpts   [outcomeCount]metric.RecordOption
	cmdOpts    [outcomeCount]metric.RecordOption
	pipeOpts   [outcomeCount]metric.RecordOption
}

var _ kv.Hook = (*metricsHook)(nil)

func (mh *metricsHook) DialHook(hook kv.DialHook) kv.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		start := time.Now()

		conn, err := hook(ctx, network, addr)

		dur := time.Since(start)

		mh.createTime.Record(ctx, milliseconds(dur), mh.dialOpts[classifyOutcome(err)])
		return conn, err
	}
}

func (mh *metricsHook) ProcessHook(hook kv.ProcessHook) kv.ProcessHook {
	return func(ctx context.Context, cmd kv.Cmder) error {
		start := time.Now()

		err := hook(ctx, cmd)

		dur := time.Since(start)

		mh.useTime.Record(ctx, milliseconds(dur), mh.cmdOpts[classifyOutcome(err)])

		return err
	}
}

func (mh *metricsHook) ProcessPipelineHook(
	hook kv.ProcessPipelineHook,
) kv.ProcessPipelineHook {
	return func(ctx context.Context, cmds []kv.Cmder) error {
		start := time.Now()

		err := hook(ctx, cmds)

		dur := time.Since(start)

		mh.useTime.Record(ctx, milliseconds(dur), mh.pipeOpts[classifyOutcome(err)])

		return err
	}
}

func milliseconds(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}
