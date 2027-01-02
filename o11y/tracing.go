package o11y

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
	"go.opentelemetry.io/otel/trace"

	"hanzo.ai/kv"
	kvcmd "hanzo.ai/kv/cmd"
)

const (
	instrumName = "hanzo.ai/kv/o11y"
)

func InstrumentTracing(rdb kv.UniversalClient, opts ...TracingOption) error {
	switch rdb := rdb.(type) {
	case *kv.Client:
		opt := rdb.Options()
		connString := formatDBConnString(opt.Network, opt.Addr)
		opts = addServerAttributes(opts, opt.Addr)
		rdb.AddHook(newTracingHook(connString, opts...))
		return nil
	case *kv.ClusterClient:
		rdb.OnNewNode(func(rdb *kv.Client) {
			opt := rdb.Options()
			opts = addServerAttributes(opts, opt.Addr)
			connString := formatDBConnString(opt.Network, opt.Addr)
			rdb.AddHook(newTracingHook(connString, opts...))
		})
		return nil
	case *kv.Ring:
		rdb.OnNewNode(func(rdb *kv.Client) {
			opt := rdb.Options()
			opts = addServerAttributes(opts, opt.Addr)
			connString := formatDBConnString(opt.Network, opt.Addr)
			rdb.AddHook(newTracingHook(connString, opts...))
		})
		return nil
	default:
		return fmt.Errorf("o11y: %T not supported", rdb)
	}
}

type tracingHook struct {
	conf *config

	spanOpts []trace.SpanStartOption
}

var _ kv.Hook = (*tracingHook)(nil)

func newTracingHook(connString string, opts ...TracingOption) *tracingHook {
	baseOpts := make([]baseOption, len(opts))
	for i, opt := range opts {
		baseOpts[i] = opt
	}
	conf := newConfig(baseOpts...)

	if conf.tracer == nil {
		conf.tracer = conf.tp.Tracer(
			instrumName,
			trace.WithInstrumentationVersion("semver:"+kv.Version()),
		)
	}
	if connString != "" {
		conf.attrs = append(conf.attrs, semconv.DBConnectionString(connString))
	}

	return &tracingHook{
		conf: conf,

		spanOpts: []trace.SpanStartOption{
			trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(conf.attrs...),
		},
	}
}

func (th *tracingHook) DialHook(hook kv.DialHook) kv.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {

		if th.conf.filterDial {
			return hook(ctx, network, addr)
		}

		ctx, span := th.conf.tracer.Start(ctx, "kv.dial", th.spanOpts...)
		defer span.End()

		conn, err := hook(ctx, network, addr)
		if err != nil {
			recordError(span, err)
			return nil, err
		}
		return conn, nil
	}
}

func (th *tracingHook) ProcessHook(hook kv.ProcessHook) kv.ProcessHook {
	return func(ctx context.Context, cmd kv.Cmder) error {

		// Check if the command should be filtered out
		if th.conf.filterProcess != nil && th.conf.filterProcess(cmd) {
			// If so, just call the next hook
			return hook(ctx, cmd)
		}

		var span trace.Span
		if !th.conf.callerEnabled && !th.conf.dbStmtEnabled {
			ctx, span = th.conf.tracer.Start(ctx, cmd.FullName(), th.spanOpts...)
		} else {
			var attrBuf [4]attribute.KeyValue
			attrs := attrBuf[:0]
			if th.conf.callerEnabled {
				fn, file, line := funcFileLine("hanzo.ai/kv")
				attrs = append(attrs,
					semconv.CodeFunction(fn),
					semconv.CodeFilepath(file),
					semconv.CodeLineNumber(line),
				)
			}

			if th.conf.dbStmtEnabled {
				cmdString := kvcmd.CmdString(cmd)
				attrs = append(attrs, semconv.DBStatement(cmdString))
			}

			var optBuf [3]trace.SpanStartOption
			n := copy(optBuf[:], th.spanOpts)
			optBuf[n] = trace.WithAttributes(attrs...)
			ctx, span = th.conf.tracer.Start(ctx, cmd.FullName(), optBuf[:n+1]...)
		}
		defer span.End()

		if err := hook(ctx, cmd); err != nil {
			recordError(span, err)
			return err
		}
		return nil
	}
}

func (th *tracingHook) ProcessPipelineHook(
	hook kv.ProcessPipelineHook,
) kv.ProcessPipelineHook {
	return func(ctx context.Context, cmds []kv.Cmder) error {

		if th.conf.filterProcessPipeline != nil && th.conf.filterProcessPipeline(cmds) {
			return hook(ctx, cmds)
		}

		var attrBuf [5]attribute.KeyValue
		attrs := attrBuf[:0]
		attrs = append(attrs,
			attribute.Int("db.kv.num_cmd", len(cmds)),
		)

		if th.conf.callerEnabled {
			fn, file, line := funcFileLine("hanzo.ai/kv")
			attrs = append(attrs,
				semconv.CodeFunction(fn),
				semconv.CodeFilepath(file),
				semconv.CodeLineNumber(line),
			)
		}

		var summary string
		if th.conf.dbStmtEnabled {
			var cmdsString string
			summary, cmdsString = kvcmd.CmdsString(cmds)
			attrs = append(attrs, semconv.DBStatement(cmdsString))
		} else {
			summary = pipelineSummary(cmds)
		}

		var optBuf [3]trace.SpanStartOption
		n := copy(optBuf[:], th.spanOpts)
		optBuf[n] = trace.WithAttributes(attrs...)

		ctx, span := th.conf.tracer.Start(ctx, "kv.pipeline "+summary, optBuf[:n+1]...)
		defer span.End()

		if err := hook(ctx, cmds); err != nil {
			recordError(span, err)
			return err
		}
		return nil
	}
}

func pipelineSummary(cmds []kv.Cmder) string {
	const numNameLimit = 10
	var unqBuf [numNameLimit]string
	unq := unqBuf[:0]

	for _, cmd := range cmds {
		if len(unq) >= numNameLimit {
			break
		}
		name := cmd.FullName()
		dup := false
		for _, prev := range unq {
			if prev == name {
				dup = true
				break
			}
		}
		if !dup {
			unq = append(unq, name)
		}
	}
	return strings.Join(unq, " ")
}

func recordError(span trace.Span, err error) {
	if err != kv.Nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
}

func formatDBConnString(network, addr string) string {
	if network == "tcp" {
		network = "kv"
	}
	return fmt.Sprintf("%s://%s", network, addr)
}

func funcFileLine(pkg string) (string, string, int) {
	const depth = 16
	var pcs [depth]uintptr
	n := runtime.Callers(3, pcs[:])
	ff := runtime.CallersFrames(pcs[:n])

	var fn, file string
	var line int
	for {
		f, ok := ff.Next()
		if !ok {
			break
		}
		fn, file, line = f.Function, f.File, f.Line
		if !strings.Contains(fn, pkg) {
			break
		}
	}

	if ind := strings.LastIndexByte(fn, '/'); ind != -1 {
		fn = fn[ind+1:]
	}

	return fn, file, line
}

// Database span attributes semantic conventions recommended server address and port
// https://opentelemetry.io/docs/specs/semconv/database/database-spans/#connection-level-attributes
func addServerAttributes(opts []TracingOption, addr string) []TracingOption {
	host, portString, err := net.SplitHostPort(addr)
	if err != nil {
		return opts
	}

	opts = append(opts, WithAttributes(
		semconv.ServerAddress(host),
	))

	// Parse the port string to an integer
	port, err := strconv.Atoi(portString)
	if err != nil {
		return opts
	}

	opts = append(opts, WithAttributes(
		semconv.ServerPort(port),
	))

	return opts
}
