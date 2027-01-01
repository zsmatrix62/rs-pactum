//go:build !embedconfig

package config

// embeddedConfig is empty unless built with -tags embedconfig and a config
// copied into pactum.embedded.toml by scripts/build.sh.
var embeddedConfig []byte
