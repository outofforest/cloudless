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
	"github.com/outofforest/cloudless/pkg/shield"
	"github.com/outofforest/logger"
	"github.com/outofforest/parallel"
)

var (
	// https://www.maxmind.com/en/accounts/1474525/geoip/downloads
	//
	//go:embed GeoLite2-City_20261218.mmdb
	geoData []byte

	// This list comes from https://fetch.spec.whatwg.org/#port-blocking.
	// Modern browsers block requests to these ports, so it's not possible to trigger connections
	// to them from legit users browsing the internet.
	ports = []uint16{
		1, 7, 9, 11, 13, 15, 17, 19, 20, 21, 22, 23, 25, 37, 42, 43, 53, 69, 77, 79, 87, 95, 101, 102, 103, 104,
		109, 110, 111, 113, 115, 117, 119, 123, 135, 137, 139, 143, 161, 179, 389, 427, 465, 512, 513, 514, 515,
		526, 530, 531, 532, 540, 548, 554, 556, 563, 587, 601, 636, 989, 990, 993, 995, 1719, 1720, 1723, 2049,
		3659, 4045, 4190, 5060, 5061, 6000, 6566, 6665, 6666, 6667, 6668, 6669, 6679, 6697, 10080,
	}
)

// Port Honey server listens on.
const Port = 1024

// Expose exposes honey service to public world.
func Expose(publicIP, honeyIP string, excludePorts ...uint16) host.Configurator {
	exclude := make(map[uint16]struct{}, len(excludePorts))
	for _, e := range excludePorts {
		exclude[e] = struct{}{}
	}

	cs := make([]host.Configurator, 0, len(ports))
	for _, p := range ports {
		if _, exists := exclude[p]; !exists {
			cs = append(cs, shield.Expose("tcp", publicIP, p, honeyIP, Port))
		}
	}

	return cloudless.Join(cs...)
}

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
