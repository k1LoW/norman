// Package version holds norman's name and version.
package version

const (
	Name    = "norman"
	Version = "0.4.1" //nostyle:repetition
)

// Revision is set at build time with -ldflags.
var Revision = "HEAD"
