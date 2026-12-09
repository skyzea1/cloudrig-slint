// Package cloudrig embeds the Linux VM bootstrap scripts shipped inside the
// single cloudrig binary so no external script files are required on Windows.
package cloudrig

import "embed"

// Files holds the embedded host bootstrap scripts.
//
//go:embed lib/bootstrap.sh
var Files embed.FS
