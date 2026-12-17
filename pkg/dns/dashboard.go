package dns

import (
	_ "embed"

	grafanatypes "github.com/outofforest/cloudless/pkg/grafana/types"
)

// Dashboard is the dashboard of DNS server.
//
//go:embed dashboard.json
var Dashboard grafanatypes.Dashboard
