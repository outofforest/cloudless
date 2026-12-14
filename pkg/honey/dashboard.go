package honey

import (
	_ "embed"

	grafanatypes "github.com/outofforest/cloudless/pkg/grafana/types"
)

// Dashboard is the dashboard of Honey server.
//
//go:embed dashboard.json
var Dashboard grafanatypes.Dashboard
