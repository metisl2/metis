// Package spec embeds the approved network upgrade schedules.
package spec

import "embed"

//go:embed networks
var Networks embed.FS
