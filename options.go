package pgfx

import (
	"crypto/tls"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/multitracer"
	"github.com/jackc/pgx/v5/pgxpool"
)

type options struct {
	isTLSOverride       bool
	tlsConfig           *tls.Config
	isTraceEnabled      bool
	traceOptions        []otelpgx.Option
	tracer              pgx.QueryTracer
	queryMetrics        QueryMetricFunc
	isSQLInQueryMetrics bool

	name        string
	state       *connState
	poolOptions []func(*pgxpool.Config)
}

// Option configures a pool. Fx supplies optional trace and metric providers
// first. Register explicit options with [Options] or [OptionsFor].
// The pool applies them in slice order.
// Nil options are ignored.
//
// Pool callbacks may run concurrently on different connections. A callback
// borrows its connection only until it returns; do not retain it or re-enter
// the same pool. Bound I/O and honor contexts when supplied.
type Option func(*options)

func makeOptions(opts ...Option) *options {
	o := &options{}

	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}

	return o
}

// WithName names the connection. The name labels fallback errors and the
// Connection field of QueryMetric, so keep it short and bounded, for example
// "node3" or "node3-replica". A nonempty [ModuleFor] name takes precedence.
// WithName on [Module] or ModuleFor(Default) leaves the Fx pool untagged.
func WithName(name string) Option {
	return func(o *options) {
		o.name = name
	}
}

// WithTLS overrides file and environment TLS settings and removes connection
// fallbacks. The last call wins. Nil disables TLS. The pool uses the supplied
// configuration directly. Do not mutate it after handing it to the pool.
func WithTLS(tlsConfig *tls.Config) Option {
	return func(o *options) {
		o.isTLSOverride = true
		o.tlsConfig = tlsConfig
	}
}

// WithPoolConfig runs each non-nil callback in option order after applying
// [Config]. Later callbacks can clear earlier hooks. A tracer built by pgfx
// and an explicit [WithTLS] override take precedence over callback settings.
func WithPoolConfig(fn func(*pgxpool.Config)) Option {
	if fn == nil {
		return nil
	}

	return func(o *options) {
		o.poolOptions = append(o.poolOptions, fn)
	}
}

// WithRuntimeParam sets a PostgreSQL startup parameter for each connection.
func WithRuntimeParam(key, value string) Option {
	return WithPoolConfig(func(cfg *pgxpool.Config) {
		setRuntimeParam(cfg.ConnConfig, key, value)
	})
}

// WithTrace enables [otelpgx] or configures the tracer installed when Fx
// supplies a trace.TracerProvider. Repeated calls append options in order.
// By default otelpgx records SQL text in span
// attributes. Use otelpgx.WithDisableSQLStatementInAttributes() to omit it.
// [WithSQLInQueryMetrics] controls only QueryMetric.SQL.
//
// [otelpgx]: https://github.com/exaring/otelpgx
func WithTrace(opts ...otelpgx.Option) Option {
	return func(o *options) {
		o.isTraceEnabled = true
		o.traceOptions = append(o.traceOptions, opts...)
	}
}

// WithTracer adds a custom pgx.QueryTracer (for example an AWS X-Ray tracer).
// The last custom tracer wins and composes with [WithTrace] and [WithQueryMetrics].
func WithTracer(tracer pgx.QueryTracer) Option {
	return func(o *options) {
		o.tracer = tracer
	}
}

// WithQueryMetrics reports query, batch and COPY metrics alongside any other
// tracers. The last callback replaces any injected [QueryMetricFunc].
// Nil disables metrics.
func WithQueryMetrics(fn QueryMetricFunc) Option {
	return func(o *options) {
		o.queryMetrics = fn
	}
}

// WithSQLInQueryMetrics includes the raw SQL in QueryMetric.SQL (default off).
// Enable only when statements are safe to expose.
func WithSQLInQueryMetrics(isIncluded bool) Option {
	return func(o *options) {
		o.isSQLInQueryMetrics = isIncluded
	}
}

func (o *options) buildTracer() pgx.QueryTracer {
	var tracers []pgx.QueryTracer

	if o.isTraceEnabled {
		tracers = append(tracers, otelpgx.NewTracer(o.traceOptions...))
	}

	if o.tracer != nil {
		tracers = append(tracers, o.tracer)
	}

	if o.queryMetrics != nil {
		tracers = append(tracers, metricsTracer{
			fn:            o.queryMetrics,
			isSQLIncluded: o.isSQLInQueryMetrics,
			connection:    o.name,
		})
	}

	if o.state != nil && o.state.breaker != nil {
		tracers = append(tracers, stateTracer{breaker: o.state.breaker})
	}

	switch len(tracers) {
	case 0:
		return nil
	case 1:
		return tracers[0]
	default:
		return multitracer.New(tracers...)
	}
}
