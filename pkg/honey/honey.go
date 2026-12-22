package honey

import (
	"context"
	_ "embed"
	"net"
	"net/netip"

	"github.com/oschwald/geoip2-golang/v2"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/outofforest/cloudless"
	"github.com/outofforest/cloudless/pkg/eye/metrics"
	"github.com/outofforest/cloudless/pkg/host"
	"github.com/outofforest/logger"
	"github.com/outofforest/parallel"
)

// https://www.maxmind.com/en/accounts/1474525/geoip/downloads
//
//go:embed GeoLite2-City_20261218.mmdb
var geoData []byte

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
	l, err := net.ListenTCP("tcp", &net.TCPAddr{
		IP:   net.IPv4zero,
		Port: Port,
	})
	if err != nil {
		return errors.WithStack(err)
	}
	defer l.Close()

	geoDB, err := geoip2.OpenBytes(geoData)
	if err != nil {
		return errors.WithStack(err)
	}
	defer geoDB.Close()

	counterAttempts := metricSet.GetOrCreateCounter("honey_attempts_total")

	return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
		spawn("watchdog", parallel.Fail, func(ctx context.Context) error {
			<-ctx.Done()
			_ = l.Close()
			return errors.WithStack(ctx.Err())
		})
		spawn("server", parallel.Fail, func(ctx context.Context) error {
			log := logger.Get(ctx)
			mask := net.CIDRMask(24, 32)
			for {
				conn, err := l.AcceptTCP()
				if err != nil {
					if ctx.Err() != nil {
						return errors.WithStack(ctx.Err())
					}
					return errors.WithStack(err)
				}

				counterAttempts.Inc()

				ip := conn.RemoteAddr().(*net.TCPAddr).IP.To4()
				if ip != nil {
					addr, ok := netip.AddrFromSlice(ip)
					if ok {
						city, err := geoDB.City(addr)
						if err == nil && city.Location.Latitude != nil && city.Location.Longitude != nil {
							log.Info("Honey connection",
								zap.Stringer("ip", ip),
								zap.Stringer("net", ip.Mask(mask)),
								zap.String("country", city.Country.Names.English),
								zap.String("city", city.City.Names.English),
								zap.Float64p("lat", city.Location.Latitude),
								zap.Float64p("lon", city.Location.Longitude))
						}
					}
				}

				_ = conn.Close()
			}
		})

		return nil
	})
}
