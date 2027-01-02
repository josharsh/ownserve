package detect

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func project(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  Plan
	}{
		{
			name: "next.js server app with pnpm",
			files: map[string]string{
				"package.json":   `{"scripts":{"dev":"next dev","build":"next build","start":"next start"},"dependencies":{"next":"15.1.0","react":"19.0.0"}}`,
				"pnpm-lock.yaml": "lockfileVersion: '9.0'",
			},
			want: Plan{Framework: "nextjs", Install: "pnpm install", Build: "pnpm run build", Start: "node_modules/.bin/next start -p $PORT"},
		},
		{
			name: "next.js static export is served as files, not run",
			files: map[string]string{
				"package.json":    `{"scripts":{"build":"next build"},"dependencies":{"next":"15.1.0"}}`,
				"next.config.mjs": "export default {\n  output: \"export\",\n  images: { unoptimized: true },\n};\n",
			},
			want: Plan{Framework: "nextjs", Install: "npm install", Build: "npm run build", StaticDirs: []string{"out"}},
		},
		{
			name: "vite react app",
			files: map[string]string{
				"package.json": `{"scripts":{"dev":"vite","build":"tsc -b && vite build","preview":"vite preview"},"dependencies":{"react":"19.0.0"},"devDependencies":{"vite":"6.0.3"}}`,
				"index.html":   `<div id="root"></div>`,
				"bun.lock":     "{}",
			},
			want: Plan{Framework: "vite", Install: "bun install", Build: "bun run build", StaticDirs: []string{"dist", "build"}},
		},
		{
			name: "create-react-app start script is a dev server and must not be run",
			files: map[string]string{
				"package.json": `{"scripts":{"start":"react-scripts start","build":"react-scripts build"},"dependencies":{"react-scripts":"5.0.1"}}`,
			},
			want: Plan{Framework: "create-react-app", Install: "npm install", Build: "npm run build", StaticDirs: []string{"build"}},
		},
		{
			name: "express api with yarn and no build step",
			files: map[string]string{
				"package.json": `{"scripts":{"start":"node server.js"},"dependencies":{"express":"4.21.2"}}`,
				"yarn.lock":    "# yarn lockfile v1",
			},
			want: Plan{Framework: "node", Install: "yarn install", Start: "yarn run start"},
		},
		{
			name: "unknown generator with only a build script",
			files: map[string]string{
				"package.json": `{"scripts":{"build":"eleventy"},"devDependencies":{"@11ty/eleventy":"3.0.0"}}`,
			},
			want: Plan{Framework: "static", Install: "npm install", Build: "npm run build", StaticDirs: []string{"dist", "build", "out", "public"}},
		},
		{
			name:  "plain html needs no install or build",
			files: map[string]string{"index.html": "<h1>hi</h1>", "style.css": "h1{color:red}"},
			want:  Plan{Framework: "static", StaticDirs: []string{"."}},
		},
		{
			name: "sveltekit with the node adapter runs the built server",
			files: map[string]string{
				"package.json":      `{"scripts":{"dev":"vite dev","build":"vite build","preview":"vite preview"},"devDependencies":{"@sveltejs/adapter-node":"5.2.0","@sveltejs/kit":"2.0.0","svelte":"5.0.0","vite":"6.0.3"}}`,
				"package-lock.json": `{}`,
			},
			want: Plan{Framework: "sveltekit", Install: "npm install", Build: "npm run build", Start: "node build"},
		},
		{
			name: "sveltekit with the static adapter serves the build output",
			files: map[string]string{
				"package.json":      `{"scripts":{"dev":"vite dev","build":"vite build","preview":"vite preview"},"devDependencies":{"@sveltejs/adapter-static":"3.0.0","@sveltejs/kit":"2.0.0","svelte":"5.0.0","vite":"6.0.3"}}`,
				"package-lock.json": `{}`,
			},
			want: Plan{Framework: "sveltekit", Install: "npm install", Build: "npm run build", StaticDirs: []string{"build"}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Detect(project(t, c.files))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("\n got %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestDetectRejectsWhatItCannotRun(t *testing.T) {
	cases := map[string]map[string]string{
		"python project":                  {"main.py": "print('hi')", "requirements.txt": "fastapi==0.115.6"},
		"package.json with no scripts":    {"package.json": `{"name":"lib","dependencies":{"lodash":"4.17.21"}}`},
		"package.json that is not json":   {"package.json": `{"scripts": {`},
		"dev script only, nothing to run": {"package.json": `{"scripts":{"dev":"nodemon index.js"}}`},
		"sveltekit, no supported adapter": {"package.json": `{"scripts":{"build":"vite build"},"devDependencies":{"@sveltejs/adapter-auto":"3.0.0","@sveltejs/kit":"2.0.0","vite":"6.0.3"}}`},
	}
	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			if plan, err := Detect(project(t, files)); err == nil {
				t.Errorf("expected an error, got plan %+v", plan)
			}
		})
	}
}
