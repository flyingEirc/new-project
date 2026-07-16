// Command new-project generates a standard Go service directory layout
// (cmd/, internal/, pkg/, doc/, CI configs, git hooks, etc.) so a new
// project can be bootstrapped with one command instead of by hand.
//
// Install once, then run from anywhere:
//
//	go install .
//	new-project -n my-service              # creates ./my-service
//	new-project -n my-service -d /etc/proj # creates /etc/proj/my-service
package main

import (
	"embed"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/template"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

const (
	dirPerm  os.FileMode = 0o750
	filePerm os.FileMode = 0o600

	// defaultModulePrefix is prepended to -name when -module isn't given,
	// matching this org's Go module layout.
	defaultModulePrefix = "codeup.aliyun.com/elecwatt/watt-iot/"
)

// projectData holds the values substituted into every template.
type projectData struct {
	Module    string // e.g. codeup.aliyun.com/elecwatt/watt-iot/new-service
	Name      string // last path segment of Module, used as binary/image name
	GoVersion string // e.g. 1.25
}

// fileSpec describes one generated file: its template name and its
// path relative to the project root.
type fileSpec struct {
	tmpl string
	dest string
	mode os.FileMode
}

var files = []fileSpec{
	{"gomod.tmpl", "go.mod", 0o644},
	{"gitignore.tmpl", ".gitignore", 0o644},
	{"golangci.yml.tmpl", ".golangci.yml", 0o644},
	{"Makefile.tmpl", "Makefile", 0o644},
	{"Jenkinsfile.tmpl", "Jenkinsfile", 0o644},
	{"Dockerfile.tmpl", "Dockerfile", 0o644},
	{"CLAUDE.md.tmpl", "CLAUDE.md", 0o644},
	{"AGENTS.md.tmpl", "AGENTS.md", 0o644},
	{"main.go.tmpl", "cmd/main.go", 0o644},
	{"pre-commit.tmpl", ".githooks/pre-commit", 0o755},
}

// emptyDirs are created with a .gitkeep placeholder so they survive
// being committed even before any real content is added.
var emptyDirs = []string{"internal", "pkg", "doc", ".claude", ".agent"}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "new-project:", err)
		os.Exit(1)
	}
}

// cliArgs are the parsed command-line flags.
type cliArgs struct {
	out     string
	initGit bool
	data    projectData
}

func run() error {
	args, err := parseArgs()
	if err != nil {
		return err
	}

	if err := generate(args.out, args.data); err != nil {
		return err
	}

	if args.initGit {
		if err := setupGit(args.out); err != nil {
			return err
		}
	}

	fmt.Printf("new-project: generated %s (module %s) in %s\n", args.data.Name, args.data.Module, args.out)
	return nil
}

// registerAlias registers two flag names bound to the same string, so
// both the short (-n) and long (-name) form work.
func registerAlias(dst *string, short, long, def, usage string) {
	flag.StringVar(dst, short, def, usage)
	flag.StringVar(dst, long, def, usage)
}

func parseArgs() (cliArgs, error) {
	var name, dir, module, goVersion string

	registerAlias(&name, "n", "name", "", "project name (required) — the project is created at <dir>/<name>")
	registerAlias(&dir, "d", "dir", ".", "parent directory to create the project in")
	registerAlias(&module, "m", "module", "", "Go module path (default: "+defaultModulePrefix+"<name>)")
	flag.StringVar(&goVersion, "go-version", defaultGoVersion(), "Go version to pin in go.mod / Dockerfile / Jenkinsfile")
	initGit := flag.Bool("git", true, "run 'git init' and wire up .githooks as core.hooksPath when the target isn't already a repo")
	flag.Parse()

	if name == "" {
		flag.Usage()
		return cliArgs{}, fmt.Errorf("-n/-name is required")
	}
	if module == "" {
		module = defaultModulePrefix + name
	}

	return cliArgs{
		out:     filepath.Join(dir, name),
		initGit: *initGit,
		data: projectData{
			Module:    module,
			Name:      name,
			GoVersion: goVersion,
		},
	}, nil
}

// generate creates the target directory, its placeholder subdirectories
// and every templated file described in `files`.
func generate(out string, data projectData) error {
	if err := os.MkdirAll(out, dirPerm); err != nil {
		return fmt.Errorf("create %s: %w", out, err)
	}

	if err := createEmptyDirs(out); err != nil {
		return err
	}

	for _, f := range files {
		if err := renderFile(f, out, data); err != nil {
			return err
		}
	}

	sumPath := filepath.Join(out, "go.sum")
	if err := os.WriteFile(sumPath, nil, filePerm); err != nil {
		return fmt.Errorf("write %s: %w", sumPath, err)
	}
	return nil
}

func createEmptyDirs(out string) error {
	for _, dir := range emptyDirs {
		full := filepath.Join(out, dir)
		if err := os.MkdirAll(full, dirPerm); err != nil {
			return fmt.Errorf("create %s: %w", full, err)
		}
		keep := filepath.Join(full, ".gitkeep")
		if err := os.WriteFile(keep, nil, filePerm); err != nil {
			return fmt.Errorf("write %s: %w", keep, err)
		}
	}
	return nil
}

func defaultGoVersion() string {
	v := strings.TrimPrefix(runtime.Version(), "go")
	if segs := strings.Split(v, "."); len(segs) >= 2 {
		return strings.Join(segs[:2], ".")
	}
	return v
}

func renderFile(f fileSpec, outDir string, data projectData) (err error) {
	tmpl, err := template.ParseFS(templatesFS, "templates/"+f.tmpl)
	if err != nil {
		return fmt.Errorf("parse template %s: %w", f.tmpl, err)
	}

	dest := filepath.Join(outDir, f.dest)
	if err = os.MkdirAll(filepath.Dir(dest), dirPerm); err != nil {
		return fmt.Errorf("create dir for %s: %w", dest, err)
	}

	// dest is built from the fixed `files` table plus the caller-supplied
	// -out directory; there is no untrusted input reaching this path.
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, f.mode) //nolint:gosec
	if err != nil {
		return fmt.Errorf("open %s: %w", dest, err)
	}
	defer func() {
		if closeErr := out.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", dest, closeErr)
		}
	}()

	if err = tmpl.Execute(out, data); err != nil {
		return fmt.Errorf("render %s: %w", dest, err)
	}
	return nil
}

// setupGit initializes a repo (if none exists yet) and points
// core.hooksPath at .githooks so the generated pre-commit hook is
// picked up automatically.
func setupGit(outDir string) error {
	gitDir := filepath.Join(outDir, ".git")
	if _, err := os.Stat(gitDir); os.IsNotExist(err) {
		if err := gitIn(outDir, "init"); err != nil {
			return err
		}
	}
	return gitIn(outDir, "config", "core.hooksPath", ".githooks")
}

// gitIn runs `git <args...>` in dir. The subcommand is always the
// literal "git" binary; args are fixed literals from setupGit, never
// user-controlled input.
func gitIn(dir string, args ...string) error {
	cmd := exec.Command("git", args...) //nolint:gosec
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return nil
}
