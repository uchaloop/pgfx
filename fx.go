package pgfx

import (
	"context"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/fx"
)

// Default selects the untagged connection.
const Default = ""

// Module provides an Fx-owned, untagged *pgxpool.Pool from an untagged
// [Config]. It is equivalent to [ModuleFor] with [Default].
var Module = ModuleFor(Default)

// Options supplies the ordered options for the untagged pool.
func Options(opts ...Option) fx.Option {
	return OptionsFor(Default, opts...)
}

// OptionsFor supplies a snapshot of the options for one pool. Register at most
// one []Option per name. For dynamic options, provide that slice directly via Fx
// with the same name as the pool. Named pools do not inherit untagged options.
func OptionsFor(name string, opts ...Option) fx.Option {
	return fx.Supply(
		fx.Annotate(
			slices.Clone(opts),
			fx.ResultTags(nameTag(name)),
		),
	)
}

// ModuleFor provides an Fx-owned *pgxpool.Pool with the same name as its
// [Config] and optional []Option. A nonempty name adds the pool to the Fx group
// "pgfx" and takes precedence over [WithName]. Use [Name] to identify pools.
// Each module also provides a lazy [Ping] with the same name. See the package
// documentation for startup and shutdown order.
func ModuleFor(name string) fx.Option {
	tag := nameTag(name)
	optionsTag := `optional:"true"`
	if name != Default {
		optionsTag = tag + " " + optionsTag
	}

	provider := fx.Provide(
		fx.Annotate(
			func(
				cfg Config,
				tracer trace.TracerProvider,
				metrics QueryMetricFunc,
				opts []Option,
			) (*pgxpool.Pool, error) {
				if name != Default {
					opts = append(slices.Clip(opts), WithName(name))
				}

				return makePool(cfg, tracer, metrics, opts)
			},
			fx.ParamTags(tag, `optional:"true"`, `optional:"true"`, optionsTag),
			fx.ResultTags(tag),
		),
		fx.Annotate(
			makePing,
			fx.ParamTags(tag, tag),
			fx.ResultTags(tag),
		),
	)

	register := fx.Invoke(
		fx.Annotate(
			registerLifecycle,
			fx.ParamTags("", tag),
		),
	)

	if name == Default {
		return fx.Module(
			"pgfx",

			provider,
			register,
		)
	}

	return fx.Module(
		"pgfx-"+name,

		provider,
		register,

		fx.Provide(
			fx.Annotate(
				func(pool *pgxpool.Pool) *pgxpool.Pool { return pool },
				fx.ParamTags(tag),
				fx.ResultTags(`group:"pgfx"`),
			),
		),
	)
}

func registerLifecycle(lc fx.Lifecycle, pool *pgxpool.Pool) {
	hook := fx.Hook{OnStop: func(context.Context) error {
		closePool(pool)

		return nil
	}}
	if state, ok := poolStates.Load(pool); ok && state.(*connState).isStartupPingEnabled {
		hook.OnStart = func(ctx context.Context) error {
			if err := pool.Ping(ctx); err != nil {
				closePool(pool)

				return err
			}

			return nil
		}
	}

	lc.Append(hook)
}

func nameTag(name string) string {
	if len(name) == 0 {
		return ""
	}

	return fmt.Sprintf("name:%q", name)
}
