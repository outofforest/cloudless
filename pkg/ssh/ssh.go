package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"

	vmetrics "github.com/VictoriaMetrics/metrics"
	"github.com/pkg/errors"
	"github.com/pkg/sftp"
	"go.uber.org/zap"
	"golang.org/x/crypto/ssh"

	"github.com/outofforest/cloudless"
	"github.com/outofforest/cloudless/pkg/eye/metrics"
	"github.com/outofforest/cloudless/pkg/host"
	"github.com/outofforest/libexec"
	"github.com/outofforest/logger"
	"github.com/outofforest/parallel"
)

// Port SSH server listens on.
const Port = 2021

var shells = []string{
	"/usr/bin/bash",
	"/bin/sh",
}

// Service returns SSH service.
func Service(authorizedKeys ...string) host.Configurator {
	set := metrics.NewSet()
	return cloudless.Join(
		cloudless.Metrics(set),
		cloudless.Service("ssh", func(ctx context.Context) error {
			if len(authorizedKeys) == 0 {
				return errors.New("no authorized keys specified")
			}

			authKeys := make([][]byte, 0, len(authorizedKeys))
			for _, k := range authorizedKeys {
				key, err := base64.StdEncoding.DecodeString(k)
				if err != nil {
					return errors.Wrapf(err, "failed to base64 decode key %q", k)
				}
				authKeys = append(authKeys, key)
			}

			_, privKey, err := ed25519.GenerateKey(nil)
			if err != nil {
				return errors.WithStack(err)
			}

			signer, err := ssh.NewSignerFromKey(privKey)
			if err != nil {
				return errors.WithStack(err)
			}

			var shell string
		loop:
			for _, sh := range shells {
				_, err := os.Stat(sh)
				switch {
				case err == nil:
					shell = sh
					break loop
				case os.IsNotExist(err):
				default:
					return errors.WithStack(err)
				}
			}

			return newServer(signer, authKeys, shell, set).Run(ctx)
		}),
	)
}

type server struct {
	config *ssh.ServerConfig
	shell  string

	counterAttempts *vmetrics.Counter
	counterSuccess  *vmetrics.Counter
	gaugeActive     *vmetrics.Gauge
}

func newServer(
	signer ssh.Signer,
	authKeys [][]byte,
	shell string,
	metricSet *metrics.Set,
) *server {
	config := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-OpenSSH_8.9p1 Ubuntu-3ubuntu0.1",
		Config: ssh.Config{
			KeyExchanges: []string{"curve25519-sha256"},
			Ciphers:      []string{"aes256-gcm@openssh.com"},
			MACs:         []string{"hmac-sha2-512-etm@openssh.com"},
		},
		BannerCallback: func(conn ssh.ConnMetadata) string {
			return "Password is presented after completing 10th level of tetris game on https://play.tetris.com. Good luck!\r\n"
		},
		PublicKeyAuthAlgorithms: []string{ssh.KeyAlgoSKED25519},
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if key.Type() != ssh.KeyAlgoSKED25519 {
				return nil, errors.New("unauthorized")
			}
			mKey := key.Marshal()
			for _, k := range authKeys {
				if bytes.Equal(mKey, k) {
					return &ssh.Permissions{}, nil
				}
			}
			return nil, errors.New("unauthorized")
		},
	}
	config.AddHostKey(signer)

	return &server{
		config:          config,
		shell:           shell,
		counterAttempts: metricSet.GetOrCreateCounter("ssh_attempts_total"),
		counterSuccess:  metricSet.GetOrCreateCounter("ssh_success_total"),
		gaugeActive:     metricSet.GetOrCreateGauge("ssh_sessions_active"),
	}
}

func (s *server) Run(ctx context.Context) error {
	l, err := net.Listen("tcp", ":"+strconv.Itoa(Port))
	if err != nil {
		return errors.WithStack(err)
	}
	defer l.Close()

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

				spawn("client", parallel.Continue, func(ctx context.Context) error {
					if err := s.client(ctx, conn); err != nil {
						logger.Get(ctx).Error("SSH connection failed.", zap.Error(err))
					}

					return nil
				})
			}
		})

		return nil
	})
}

func (s *server) client(ctx context.Context, conn net.Conn) error {
	defer conn.Close()

	s.counterAttempts.Inc()

	sConn, newCh, reqCh, err := ssh.NewServerConn(conn, s.config)
	if err != nil {
		return errors.WithStack(err)
	}

	s.counterSuccess.Inc()

	s.gaugeActive.Inc()
	defer s.gaugeActive.Dec()

	return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
		spawn("req", parallel.Exit, func(ctx context.Context) error {
			defer sConn.Close()

			for {
				select {
				case <-ctx.Done():
					return errors.WithStack(ctx.Err())
				case req, ok := <-reqCh:
					if !ok {
						return errors.WithStack(ctx.Err())
					}
					if req.WantReply {
						if err := req.Reply(false, nil); err != nil {
							return errors.WithStack(err)
						}
					}
				}
			}
		})
		spawn("channels", parallel.Exit, func(ctx context.Context) error {
			for chReq := range newCh {
				spawn("channel", parallel.Continue, func(ctx context.Context) error {
					switch chReq.ChannelType() {
					case "session":
						if err := s.sessionHandler(ctx, chReq, reqCh); err != nil {
							logger.Get(ctx).Error("SSH session failed.", zap.Error(err))
						}
					case "direct-tcpip":
						if err := forwardHandler(ctx, chReq, reqCh); err != nil {
							logger.Get(ctx).Error("SSH forwarding failed.", zap.Error(err))
						}
					default:
						if err := chReq.Reject(ssh.UnknownChannelType, "unknown channel type"); err != nil {
							return errors.WithStack(err)
						}
						return nil
					}

					return nil
				})
			}

			return errors.WithStack(ctx.Err())
		})

		return nil
	})
}

//nolint:gocyclo
func (s *server) sessionHandler(
	ctx context.Context,
	chReq ssh.NewChannel,
	reqCh <-chan *ssh.Request,
) error {
	ch, reqCh, err := chReq.Accept()
	if err != nil {
		return errors.WithStack(err)
	}
	defer ch.Close()

	return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
		var ptm, pts *os.File
		for req := range reqCh {
			switch req.Type {
			case "subsystem":
				if len(req.Payload) < 4 {
					return errors.New("invalid payload")
				}
				sysLen := binary.BigEndian.Uint32(req.Payload[:4])
				if uint32(len(req.Payload)) < 4+sysLen {
					return errors.New("invalid payload")
				}
				sys := string(req.Payload[4 : 4+sysLen])

				switch sys {
				case "sftp":
					s, err := sftp.NewServer(ch)
					if err != nil {
						return errors.WithStack(err)
					}

					spawn("sftp", parallel.Exit, func(ctx context.Context) error {
						return s.Serve()
					})
					spawn("watchdog", parallel.Fail, func(ctx context.Context) error {
						defer ch.Close()

						<-ctx.Done()
						return errors.WithStack(ctx.Err())
					})
				default:
					if req.WantReply {
						if err := req.Reply(false, nil); err != nil {
							return errors.WithStack(err)
						}
					}
				}
			case "exec":
				if len(req.Payload) < 4 {
					return errors.New("invalid payload")
				}
				cmdLen := binary.BigEndian.Uint32(req.Payload[:4])
				if uint32(len(req.Payload)) < 4+cmdLen {
					return errors.New("invalid payload")
				}

				cmdStr := string(req.Payload[4 : 4+cmdLen])

				r, w, err := os.Pipe()
				if err != nil {
					return errors.WithStack(err)
				}

				spawn("cmd", parallel.Exit, func(ctx context.Context) error {
					defer ch.Close()

					cmd := exec.Command("sh", "-c", cmdStr)
					cmd.Stdin = r
					cmd.Stdout = ch
					cmd.Stderr = ch

					return libexec.Exec(ctx, cmd)
				})
				spawn("copy", parallel.Fail, func(ctx context.Context) error {
					_, err := io.Copy(w, ch)
					if ctx.Err() != nil {
						return errors.WithStack(ctx.Err())
					}
					return errors.WithStack(err)
				})
			case "shell":
				// We only accept the default shell
				// (i.e. no command in the Payload)
				if err := req.Reply(len(req.Payload) == 0, nil); err != nil {
					return errors.WithStack(err)
				}
			case "pty-req":
				if ptm != nil {
					if err := req.Reply(false, nil); err != nil {
						return errors.WithStack(err)
					}
				}

				if len(req.Payload) < 4 {
					return errors.New("invalid payload")
				}
				termLen := int(req.Payload[3])

				if len(req.Payload) < termLen+4 {
					return errors.New("invalid payload")
				}
				w, h, err := parseDims(req.Payload[termLen+4:])
				if err != nil {
					return err
				}

				ptm, err = os.OpenFile("/dev/pts/ptmx", os.O_RDWR, 0)
				if err != nil {
					return errors.WithStack(err)
				}
				defer ptm.Close()

				if err := setWinsize(ptm.Fd(), w, h); err != nil {
					return err
				}

				ptsName, err := name(ptm)
				if err != nil {
					return errors.WithStack(err)
				}
				if err := unlock(ptm); err != nil {
					return errors.WithStack(err)
				}

				pts, err = os.OpenFile(ptsName, os.O_RDWR|syscall.O_NOCTTY, 0)
				if err != nil {
					return errors.WithStack(err)
				}
				defer pts.Close()

				spawn("bash", parallel.Exit, func(ctx context.Context) error {
					defer ch.Close()
					defer ptm.Close()
					defer pts.Close()

					cmd := exec.Command(s.shell)
					cmd.Dir = "/root"
					cmd.SysProcAttr = &syscall.SysProcAttr{
						Ctty: int(pts.Fd()),
					}
					cmd.Stdin = pts
					cmd.Stdout = pts
					cmd.Stderr = pts

					return libexec.Exec(ctx, cmd)
				})
				spawn("copy1", parallel.Fail, func(ctx context.Context) error {
					_, err := io.Copy(ptm, ch)
					if ctx.Err() != nil {
						return errors.WithStack(ctx.Err())
					}
					return errors.WithStack(err)
				})
				spawn("copy2", parallel.Fail, func(ctx context.Context) error {
					_, err := io.Copy(ch, ptm)
					if ctx.Err() != nil {
						return errors.WithStack(ctx.Err())
					}
					return errors.WithStack(err)
				})

				if err := req.Reply(true, nil); err != nil {
					return errors.WithStack(err)
				}
			case "window-change":
				if ptm == nil {
					continue
				}

				w, h, err := parseDims(req.Payload)
				if err != nil {
					return err
				}
				if err := setWinsize(ptm.Fd(), w, h); err != nil {
					return err
				}
			}
		}

		return errors.WithStack(ctx.Err())
	})
}

func forwardHandler(ctx context.Context, chReq ssh.NewChannel, reqCh <-chan *ssh.Request) error {
	data := directTCPData{}
	if err := ssh.Unmarshal(chReq.ExtraData(), &data); err != nil {
		return errors.WithStack(err)
	}

	dest := net.JoinHostPort(data.DestAddr, strconv.Itoa(int(data.DestPort)))

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", dest)
	if err != nil {
		if err := chReq.Reject(ssh.ConnectionFailed, "connection failed"); err != nil {
			return errors.WithStack(err)
		}
		return nil
	}
	defer conn.Close()

	ch, reqCh, err := chReq.Accept()
	if err != nil {
		return errors.WithStack(err)
	}
	defer ch.Close()

	return parallel.Run(ctx, func(ctx context.Context, spawn parallel.SpawnFn) error {
		spawn("req", parallel.Exit, func(ctx context.Context) error {
			ssh.DiscardRequests(reqCh)
			return errors.WithStack(ctx.Err())
		})
		spawn("copy1", parallel.Fail, func(ctx context.Context) error {
			defer ch.Close()
			defer conn.Close()

			_, err := io.Copy(conn, ch)
			if ctx.Err() != nil {
				return errors.WithStack(ctx.Err())
			}
			return errors.WithStack(err)
		})
		spawn("copy2", parallel.Fail, func(ctx context.Context) error {
			defer ch.Close()
			defer conn.Close()

			_, err := io.Copy(ch, conn)
			if ctx.Err() != nil {
				return errors.WithStack(ctx.Err())
			}
			return errors.WithStack(err)
		})

		return errors.WithStack(ctx.Err())
	})
}

type winSize struct {
	Height uint16
	Width  uint16
	x      uint16 // unused
	y      uint16 // unused
}

func setWinsize(fd uintptr, w, h uint32) error {
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(syscall.TIOCSWINSZ), uintptr(unsafe.Pointer(&winSize{
		Width:  uint16(w),
		Height: uint16(h),
	})))
	if err != 0 {
		return errors.WithStack(err)
	}

	return nil
}

// parseDims extracts terminal dimensions (width x height) from the provided buffer.
func parseDims(b []byte) (uint32, uint32, error) {
	if len(b) < 8 {
		return 0, 0, errors.New("invalid payload")
	}
	w, h := binary.BigEndian.Uint32(b), binary.BigEndian.Uint32(b[4:])
	return w, h, nil
}

func name(f *os.File) (string, error) {
	var n uint32
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n)))
	if err != 0 {
		return "", errors.WithStack(err)
	}
	return "/dev/pts/" + strconv.Itoa(int(n)), nil
}

func unlock(f *os.File) error {
	var u int32
	// use TIOCSPTLCK with a pointer to zero to clear the lock.
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&u)))
	if err != 0 {
		return errors.WithStack(err)
	}
	return nil
}

type directTCPData struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}
