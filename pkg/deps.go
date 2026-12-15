//nolint:lll,revive,godoclint,godot
package pkg

const (
	// https://hub.docker.com/_/node
	// 26.15.0-alpine3.25
	NodeDockerImage = "node@sha256:1901ffc4729c63a7d7da13cd16ed929906263dae22d7f6dad02bdbb0dd4ecad8"

	// https://hub.docker.com/_/busybox
	// 1.38.0-musl
	BusyboxDockerImage = "busybox@sha256:6270d1613df4d3be758e193aae3d12e40cd68eee901e133054524672ea89a4e6"

	// https://hub.docker.com/r/roundcube/roundcubemail
	// 1.7.7-apache
	RoundcubeDockerImage = "roundcube/roundcubemail@sha256:078f4be6a36bb093c62f7a9486544f0c1df03a5be71f2286089a5000ad424b29"

	// https://hub.docker.com/r/grafana/grafana
	// 13.4.0-distroless-slim
	GrafanaDockerImage = "grafana/grafana@sha256:c57432b41b1c8fb787dc05d2ce14b214a91a89d1876bc0b6175eb3578a4dd8da"

	// https://hub.docker.com/r/grafana/loki
	// 3.7.11-amd64
	LokiDockerImage = "grafana/loki@sha256:a553c31d41ebd82bc676c87835bbfd6d7625b5382d1884fe124fc81de01c3461"

	// https://hub.docker.com/r/prom/prometheus
	// v3.17.0-distroless
	PrometheusDockerImage = "prom/prometheus@sha256:cc27bd40a811a539a63172b72dfe244b1c20a61ef64636d15c237b0e680e03b9"

	// https://github.com/letsencrypt/pebble/pkgs/container/pebble
	// 2.10.3
	PebbleDockerImage = "ghcr.io/letsencrypt/pebble@sha256:b436c398c723ca209129218e907a3c3fdcaeab71bc42e5bdef819645ad94ac37"
)
