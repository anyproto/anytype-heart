//go:build envnetworkcustom

package config

import _ "embed"

//go:embed nodes/custom.yml
var nodesConfYmlBytes []byte

// packagedNetworkIsCustom: the network built into this binary is not the
// production one.
const packagedNetworkIsCustom = true

const embeddedProduction = false
