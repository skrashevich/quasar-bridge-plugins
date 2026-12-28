// Package bundled embeds the same offline scripts that plugin authors can copy.
package bundled

import "embed"

//go:embed template/sh/*.json template/sh/*.sh examples/counter/*.json examples/counter/*.sh examples/station-status/*.json examples/station-status/*.sh
var Scripts embed.FS

//go:embed airplay/plugin.base.json
var ReceiverDefaults []byte

// Examples is used by Bridge's integration tests. The production binary only
// references Scripts and ReceiverDefaults, not these test fixtures.
//
//go:embed template/*/*.json examples/*/*.json examples/stopwatch/*.sh airplay/plugin.base.json
var Examples embed.FS
