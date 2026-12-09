package workflow

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/evanw/esbuild/pkg/api"
)

// Source reads files of the ledger at one commit (workflow_rev).
type Source interface { //nostyle:ifacenames
	ReadFile(ctx context.Context, path string) ([]byte, bool, error)
}

type Bundle struct {
	Workflow  string
	JS        string
	SourceMap []byte
}

const ns = "ledger"

// Build bundles workflows/<name>/main.ts. Every import is resolved from the ledger commit behind
// src; npm packages and paths outside the ledger cannot be imported.
func Build(ctx context.Context, src Source, name string) (*Bundle, error) {
	entry := "workflows/" + name + "/main.ts"
	if ok, err := exists(ctx, src, entry); err != nil {
		return nil, err
	} else if !ok {
		return nil, fmt.Errorf("workflow %q not found (%s)", name, entry)
	}
	plugin := api.Plugin{
		Name: "ledger",
		Setup: func(b api.PluginBuild) {
			b.OnResolve(api.OnResolveOptions{Filter: ".*"}, func(a api.OnResolveArgs) (api.OnResolveResult, error) {
				if a.Path == "norman" {
					return api.OnResolveResult{Path: "norman", External: true}, nil
				}
				if a.Kind == api.ResolveEntryPoint {
					return api.OnResolveResult{Path: a.Path, Namespace: ns}, nil
				}
				if !strings.HasPrefix(a.Path, "./") && !strings.HasPrefix(a.Path, "../") {
					return api.OnResolveResult{}, fmt.Errorf("cannot import %q: only relative imports of files in the ledger are allowed", a.Path)
				}
				p := path.Clean(path.Join(path.Dir(a.Importer), a.Path))
				if p == ".." || strings.HasPrefix(p, "../") || !strings.HasPrefix(p, "workflows/") {
					return api.OnResolveResult{}, fmt.Errorf("cannot import %q: outside workflows/", a.Path)
				}
				for _, cand := range []string{p, p + ".ts", p + "/index.ts"} {
					ok, err := exists(ctx, src, cand)
					if err != nil {
						return api.OnResolveResult{}, err
					}
					if ok {
						return api.OnResolveResult{Path: cand, Namespace: ns}, nil
					}
				}
				return api.OnResolveResult{}, fmt.Errorf("cannot resolve %q from %s", a.Path, a.Importer)
			})
			b.OnLoad(api.OnLoadOptions{Filter: ".*", Namespace: ns}, func(a api.OnLoadArgs) (api.OnLoadResult, error) {
				data, ok, err := src.ReadFile(ctx, a.Path)
				if err != nil {
					return api.OnLoadResult{}, err
				}
				if !ok {
					return api.OnLoadResult{}, fmt.Errorf("%s not found", a.Path)
				}
				s := string(data)
				loader := api.LoaderTS
				switch path.Ext(a.Path) {
				case ".js", ".mjs":
					loader = api.LoaderJS
				case ".json":
					loader = api.LoaderJSON
				}
				return api.OnLoadResult{Contents: &s, Loader: loader}, nil
			})
		},
	}
	res := api.Build(api.BuildOptions{
		EntryPoints:   []string{entry},
		Bundle:        true,
		Write:         false,
		Format:        api.FormatESModule,
		Platform:      api.PlatformNeutral,
		Target:        api.ES2023,
		External:      []string{"norman"},
		Outfile:       BundleFile,
		AbsWorkingDir: "/",
		Sourcemap:     api.SourceMapExternal,
		LogLevel:      api.LogLevelSilent,
		Plugins:       []api.Plugin{plugin},
	})
	if len(res.Errors) > 0 {
		var msgs []string
		for _, m := range res.Errors {
			loc := ""
			if m.Location != nil {
				loc = fmt.Sprintf("%s:%d:%d: ", m.Location.File, m.Location.Line, m.Location.Column)
			}
			msgs = append(msgs, loc+m.Text)
		}
		return nil, errors.New("bundle " + name + ": " + strings.Join(msgs, "; "))
	}
	b := &Bundle{Workflow: name}
	for _, f := range res.OutputFiles {
		switch {
		case strings.HasSuffix(f.Path, ".map"):
			b.SourceMap = f.Contents
		case strings.HasSuffix(f.Path, ".js"):
			b.JS = string(f.Contents)
		}
	}
	if b.JS == "" {
		return nil, fmt.Errorf("bundle %s: no output", name)
	}
	return b, nil
}

func exists(ctx context.Context, src Source, p string) (bool, error) {
	_, ok, err := src.ReadFile(ctx, p)
	return ok, err
}
