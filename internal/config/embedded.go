//go:build embedconfig

package config

import _ "embed"

//go:embed pactum.embedded.toml
var embeddedConfig []byte
