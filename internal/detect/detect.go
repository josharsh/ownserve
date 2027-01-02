// Package detect works out how to install, build and run a project from its files.
package detect

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"github.com/josharsh/ownserve/internal/paths"
)

// Plan is how ownserve builds and runs one project.
// Server apps have Start set and must listen on $PORT.
// Static sites have StaticDirs set: the first one holding index.html is served.
type Plan struct {
	Framework  string   `json:"framework"`
	Install    string   `json:"install,omitempty"`
	Build      string   `json:"build,omitempty"`
	Start      string   `json:"start,omitempty"`
	StaticDirs []string `json:"staticDirs,omitempty"`
}

var nextExport = regexp.MustCompile(`output\s*:\s*['"]export['"]`)

func packageManager(dir string) string {
	for _, c := range [][2]string{
		{"pnpm-lock.yaml", "pnpm"},
		{"yarn.lock", "yarn"},
		{"bun.lockb", "bun"},
		{"bun.lock", "bun"},
	} {
		if paths.Exists(filepath.Join(dir, c[0])) {
			return c[1]
		}
	}
	return "npm"
}

func nextStaticExport(dir string) bool {
	for _, name := range []string{"next.config.js", "next.config.mjs", "next.config.ts", "next.config.cjs"} {
		if raw, err := os.ReadFile(filepath.Join(dir, name)); err == nil && nextExport.Match(raw) {
			return true
		}
	}
	return false
}

func Detect(dir string) (Plan, error) {
	hasIndex := paths.Exists(filepath.Join(dir, "index.html"))
	raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		if hasIndex {
			return Plan{Framework: "static", StaticDirs: []string{"."}}, nil
		}
		return Plan{}, fmt.Errorf("no package.json or index.html found — ownserve deploys Node and static sites for now")
	}

	var pkg struct {
		Scripts         map[string]string `json:"scripts"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return Plan{}, fmt.Errorf("package.json is not valid JSON: %w", err)
	}
	has := func(dep string) bool {
		_, a := pkg.Dependencies[dep]
		_, b := pkg.DevDependencies[dep]
		return a || b
	}

	pm := packageManager(dir)
	p := Plan{Install: pm + " install"}
	if pkg.Scripts["build"] != "" {
		p.Build = pm + " run build"
	}

	// Known static frameworks are checked before the generic "start" script:
	// create-react-app's `start` is a dev server, not something to run in production.
	switch {
	case has("next"):
		p.Framework = "nextjs"
		if p.Build == "" {
			p.Build = "node_modules/.bin/next build"
		}
		if nextStaticExport(dir) {
			p.StaticDirs = []string{"out"}
		} else {
			p.Start = "node_modules/.bin/next start -p $PORT"
		}
	case has("astro"):
		p.Framework = "astro"
		p.StaticDirs = []string{"dist"}
	case has("@sveltejs/kit"):
		p.Framework = "sveltekit"
		switch {
		case has("@sveltejs/adapter-node"):
			p.Start = "node build"
		case has("@sveltejs/adapter-static"):
			p.StaticDirs = []string{"build"}
		default:
			return Plan{}, fmt.Errorf("sveltekit needs @sveltejs/adapter-node or @sveltejs/adapter-static so ownserve knows how to run it")
		}
	case has("vite"):
		p.Framework = "vite"
		p.StaticDirs = []string{"dist", "build"}
	case has("react-scripts"):
		p.Framework = "create-react-app"
		p.StaticDirs = []string{"build"}
	case pkg.Scripts["start"] != "":
		p.Framework = "node"
		p.Start = pm + " run start"
	case p.Build != "":
		p.Framework = "static"
		p.StaticDirs = []string{"dist", "build", "out", "public"}
	case hasIndex:
		return Plan{Framework: "static", StaticDirs: []string{"."}}, nil
	default:
		return Plan{}, fmt.Errorf("package.json has no build or start script, so ownserve doesn't know how to run this")
	}
	return p, nil
}
