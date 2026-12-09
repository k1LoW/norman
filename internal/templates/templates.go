// Package templates holds the files `norman init` and `norman types` place in the ledger.
package templates

import (
	"embed"
	"io/fs"
	"regexp"
	"strings"
)

//go:embed all:files
var files embed.FS

// SDKVersion must match the "norman-sdk-version" line in files/workflows/norman.d.ts.
const SDKVersion = "2"

const (
	TypesPath    = "workflows/norman.d.ts"
	TSConfigPath = "workflows/tsconfig.json"
)

// All returns every template file keyed by its ledger path.
func All() map[string][]byte {
	out := map[string][]byte{}
	_ = fs.WalkDir(files, "files", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		out[strings.TrimPrefix(p, "files/")] = b
		return nil
	})
	return out
}

func File(path string) []byte {
	b, _ := files.ReadFile("files/" + path)
	return b
}

var versionRe = regexp.MustCompile(`(?m)^// norman-sdk-version: (\S+)`)

// TypesVersion extracts the SDK version recorded in a norman.d.ts.
func TypesVersion(b []byte) string {
	m := versionRe.FindSubmatch(b)
	if m == nil {
		return ""
	}
	return string(m[1])
}
