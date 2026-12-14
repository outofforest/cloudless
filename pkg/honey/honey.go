package honey

import (
	"context"
	"net"
	"strconv"

	"github.com/pkg/errors"

	"github.com/outofforest/cloudless"
	"github.com/outofforest/cloudless/pkg/eye/metrics"
	"github.com/outofforest/cloudless/pkg/host"
	"github.com/outofforest/parallel"
)

// Port Honey server listens on.
const Port = 1024

// Service returns Honey service.
func Service() host.Configurator {
	set := metrics.NewSet()
	return cloudless.Join(
		cloudless.Metrics(set),
		cloudless.Service("honey", func(ctx context.Context) error {
			return run(ctx, set)
		}),
	)
}
func run(ctx context.Context, metricSet *metrics.Set) error {
	l, err := net.Listen("tcp", ":"+strconv.Itoa(Port))
	if err != nil {
		return errors.WithStack(err)
	}
	defer l.Close()

	counterAttempts := metricSet.GetOrCreateCounter("honey_attempts_total")

	return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
		spawn("watchdog", parallel.Fail, func(ctx context.Context) error {
			<-ctx.Done()
			_ = l.Close()
			return errors.WithStack(ctx.Err())
		})
		spawn("server", parallel.Fail, func(ctx context.Context) error {
			for {
				conn, err := l.Accept()
				if err != nil {
					if ctx.Err() != nil {
						return errors.WithStack(ctx.Err())
					}
					return errors.WithStack(err)
				}
				_ = conn.Close()

				counterAttempts.Inc()
			}
		})

		return nil
	})
}
