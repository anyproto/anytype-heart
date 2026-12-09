//go:build !envnetworkcustom

package config

import _ "embed"

//go:embed nodes/production.yml
var nodesConfYmlBytes []byte

// packagedNetworkIsCustom: the network built into this binary is not the
// production one.
const packagedNetworkIsCustom = false

const embeddedProduction = true
