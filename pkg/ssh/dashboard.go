package ssh

import (
	_ "embed"

	grafanatypes "github.com/outofforest/cloudless/pkg/grafana/types"
)

// Dashboard is the dashboard of SSH server.
//
//go:embed dashboard.json
var Dashboard grafanatypes.Dashboard
