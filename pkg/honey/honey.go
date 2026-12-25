package honey

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	_ "embed"
	"net"
	"net/netip"

	"github.com/oschwald/geoip2-golang/v2"
	"github.com/pkg/errors"
	"go.uber.org/zap"
	"golang.org/x/crypto/ssh"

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

	counterConnections := metricSet.GetOrCreateCounter("honey_connections_total")
	counterAttempts := metricSet.GetOrCreateCounter("honey_attempts_total")

	log := logger.Get(ctx)
	mask := net.CIDRMask(24, 32)

	config := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-OpenSSH_8.9p1 Ubuntu-3ubuntu0.1",
		Config: ssh.Config{
			KeyExchanges: []string{
				"curve25519-sha256",
				"curve25519-sha256@libssh.org",
				"ecdh-sha2-nistp256",
				"ecdh-sha2-nistp384",
				"ecdh-sha2-nistp521",
				"diffie-hellman-group16-sha512",
				"diffie-hellman-group14-sha256",
			},
			Ciphers: []string{
				"chacha20-poly1305@openssh.com",
				"aes128-ctr", "aes192-ctr", "aes256-ctr",
				"aes128-gcm@openssh.com", "aes256-gcm@openssh.com",
			},
			MACs: []string{
				"hmac-sha2-256-etm@openssh.com",
				"hmac-sha2-512-etm@openssh.com",
				"hmac-sha2-256",
				"hmac-sha2-512",
				"hmac-sha1",
			},
		},
		BannerCallback: func(conn ssh.ConnMetadata) string {
			return "Password is presented after completing 10th level of tetris game on https://play.tetris.com. Good luck!\r\n"
		},
		PasswordCallback: func(conn ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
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

			return nil, errors.New("invalid password")
		},
	}

	rsaKey, err := rsa.GenerateKey(rand.Reader, 3072)
	if err != nil {
		return errors.WithStack(err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return errors.WithStack(err)
	}
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return errors.WithStack(err)
	}

	rsaSigner, err := ssh.NewSignerFromKey(rsaKey)
	if err != nil {
		return errors.WithStack(err)
	}
	ecSigner, err := ssh.NewSignerFromKey(ecKey)
	if err != nil {
		return errors.WithStack(err)
	}
	edSigner, err := ssh.NewSignerFromKey(edKey)
	if err != nil {
		return errors.WithStack(err)
	}

	config.AddHostKey(rsaSigner)
	config.AddHostKey(ecSigner)
	config.AddHostKey(edSigner)

	return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
		spawn("watchdog", parallel.Fail, func(ctx context.Context) error {
			<-ctx.Done()
			_ = l.Close()
			return errors.WithStack(ctx.Err())
		})
		spawn("server", parallel.Continue, func(ctx context.Context) error {
			for {
				conn, err := l.AcceptTCP()
				if err != nil {
					if ctx.Err() != nil {
						return errors.WithStack(ctx.Err())
					}
					return errors.WithStack(err)
				}

				counterConnections.Inc()

				_, _, _, _ = ssh.NewServerConn(conn, config)
				_ = conn.Close()
			}
		})

		return nil
	})
}
