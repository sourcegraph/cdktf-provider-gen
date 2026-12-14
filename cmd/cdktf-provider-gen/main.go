package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/template"

	hcversion "github.com/hashicorp/go-version"
	hcproduct "github.com/hashicorp/hc-install/product"
	tfreleases "github.com/hashicorp/hc-install/releases"
	cp "github.com/otiai10/copy"
	"github.com/pkg/errors"
	"github.com/sourcegraph/log"
	"github.com/sourcegraph/run"
	"github.com/urfave/cli/v2"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"

	"github.com/sourcegraph/cdktf-provider-gen/internal/observability"
	"github.com/sourcegraph/cdktf-provider-gen/internal/output"
	"github.com/sourcegraph/cdktf-provider-gen/pkg/cdktf"
	"github.com/sourcegraph/cdktf-provider-gen/pkg/generator"
)

func main() {
	liblog := observability.InitLogs("cdktf-provider-gen", "dev")
	defer liblog.Sync()

	sort.Sort(cli.CommandsByName(gen.Commands))
	sort.Sort(cli.FlagsByName(gen.Flags))

	if err := gen.Run(os.Args); err != nil {
		_ = output.Render(output.FormatText, err)
		os.Exit(1)
	}
}

var (
	//go:embed package.json
	packageJSONTemplateString string
	packageJSONTemplate       = template.Must(template.New("").Parse(packageJSONTemplateString))
)

const (
	defaultNodeOptions = "--max-old-space-size=16384"
)

type projectTemplateData struct {
	Config      generator.Config
	PackageName string
	ModuleName  string

	Deps cdktnDependencies
}

var gen = &cli.App{
	Name: "cdktf-provider-gen",
	Flags: []cli.Flag{
		configFlag,
		cdktnVersionFlag,
		keepFlag,
	},
	UsageText: `
# Generate the Google provider
cdktf-provider-gen -config google.yaml

# Use a specific version of CDK-Terrain
cdktf-provider-gen -config google.yaml -cdktn-version 0.24.0
    `,
	Action: func(c *cli.Context) error {
		logger := log.Scoped("gen")

		// TODO: add validation
		cdktnVersion := cdktnVersionFlag.Get(c)
		logger = logger.With(log.String("cdktn.version", cdktnVersion))

		// Workaround for lack of well-supported Terraform toolchains for Bazel:
		// so we need to bring our own terraform and configure it in the path
		// so the cdktn-cli npm package can access it.
		tfInstallDir, err := os.MkdirTemp("", "tf-bin")
		if err != nil {
			return errors.Wrap(err, "create temp tf-bin dir")
		}
		defer os.RemoveAll(tfInstallDir)
		installer := &tfreleases.ExactVersion{
			Product: hcproduct.Terraform,
			Version: hcversion.Must(hcversion.NewVersion("1.5.5")),
		}
		installer.InstallDir = tfInstallDir
		_, err = installer.Install(c.Context)
		if err != nil {
			return errors.Wrap(err, "install terraform")
		}
		_ = os.Setenv("PATH", tfInstallDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		// Resolve node's real bin directory from the parent process's cwd and
		// prepend it to PATH so subprocesses use the same node/npm regardless of
		// the subprocess cwd. Shim-based version managers (asdf, etc.) resolve
		// node based on the cwd's .tool-versions, so without this the subprocess
		// running in tmpDir would fall back to a different node than the parent.
		nodeEnv, err := resolveNodeEnv(c.Context)
		if err != nil {
			return errors.Wrap(err, "resolve node env")
		}
		logger = logger.With(
			log.String("node.binDir", nodeEnv.binDir),
			log.String("node.version", nodeEnv.version),
		)
		_ = os.Setenv("PATH", nodeEnv.binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		b, err := os.ReadFile(configFlag.Get(c))
		if err != nil {
			return errors.Wrap(err, "read config file")
		}
		config, err := generator.NewConfig(b)
		if err != nil {
			return errors.Wrapf(err, "parse config file %q", configFlag.Get(c))
		}

		logger = logger.With(log.String("name", config.Name))
		if config.Provider != nil {
			logger = logger.With(
				log.String("provider.name", config.Provider.Name),
				log.String("provider.source", config.Provider.Source),
				log.String("provider.version", config.Provider.Version),
			)
		}
		if config.Module != nil {
			logger = logger.With(
				log.String("module.source", config.Module.Source),
				log.String("module.version", config.Module.Version),
			)
		}

		m := cdktf.Manifest{
			Language:         "typescript",
			App:              "echo noop",
			SendCrashReports: false,
			ProjectID:        "noop",
		}
		if config.Provider != nil {
			// this is a special handling for provider name with hyphens
			providerName, ok := Last(strings.Split(config.Provider.Source, "/"))
			if !ok {
				return errors.Errorf("provider name not found: %q", config.Provider.Source)
			}
			config.Provider.Name = providerName
			m.TerraformProviders = []cdktf.Source{
				*config.Provider,
			}
		}
		if config.Module != nil {
			config.Module.Name = config.Name
			m.TerraformModules = []cdktf.Source{
				*config.Module,
			}
		}
		var cdktfJSON bytes.Buffer
		enc := json.NewEncoder(&cdktfJSON)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(m); err != nil {
			return errors.Wrap(err, "marshal cdktf.json")
		}

		deps, err := fetchCdktnDependencies(c.Context, cdktnVersion)
		if err != nil {
			return errors.Wrap(err, "fetch CDK-Terrain dependencies")
		}
		deps.Cdktn = cdktnVersion

		data := projectTemplateData{
			Config:      *config,
			PackageName: config.Target.Go.PackageName,
			ModuleName:  config.Target.Go.ModuleName,
			Deps:        *deps,
		}
		var packageJSON bytes.Buffer
		if err := packageJSONTemplate.Execute(&packageJSON, data); err != nil {
			return errors.Wrap(err, "render package.json")
		}

		tmpDir, err := os.MkdirTemp("", "cdktfprovidergen")
		if err != nil {
			return errors.Wrap(err, "create temp dir")
		}
		if !keepFlag.Get(c) {
			defer os.RemoveAll(tmpDir)
		}
		logger = logger.With(log.String("tmpDir", tmpDir))

		logger.Debug("write package.json")
		if err := os.WriteFile(filepath.Join(tmpDir, "package.json"), packageJSON.Bytes(), 0644); err != nil {
			return errors.Wrap(err, "write package.json")
		}
		logger.Debug("write cdktf.json")
		if err := os.WriteFile(filepath.Join(tmpDir, "cdktf.json"), cdktfJSON.Bytes(), 0644); err != nil {
			return errors.Wrap(err, "write cdktf.json")
		}

		logger.Debug("compiling CDK-Terrain provider code")
		cmdCtx := observability.LogCommands(c.Context, logger)
		for _, cmd := range []string{
			"npm install --no-save",
			"npm run fetch",
			"npm run compile",
			"rm -rf ./src", // remove the source code dir `./src`, we only need `./lib`, shave off a few extra bytes
			"npm run pkg:go",
		} {
			runner := run.Cmd(cmdCtx, cmd).Dir(tmpDir).Environ(os.Environ())
			env := map[string]string{"GOWORK": "off"}
			if os.Getenv("NODE_OPTIONS") == "" {
				env["NODE_OPTIONS"] = defaultNodeOptions
			}
			runner = runner.Env(env)
			if err := runner.Run().Wait(); err != nil {
				return errors.Wrapf(err, "run: %q", cmd)
			}
			if cmd == "npm run fetch" && len(config.Resources) > 0 {
				if err := pruneResources(filepath.Join(tmpDir, "src"), config.Resources); err != nil {
					return errors.Wrap(err, "prune resources")
				}
			}
		}

		srcDir := filepath.Join(tmpDir, "dist", "go", config.Target.Go.PackageName)
		logger = logger.With(log.String("srcDir", srcDir))
		logger.Debug("pinning CDK-Terrain Go dependencies")
		if err := pinCdktnGoDependencies(c.Context, cdktnVersion, fmt.Sprintf("%s/go.mod", srcDir)); err != nil {
			return errors.Wrap(err, "pin CDK-Terrain Go dependencies")
		}

		cwd, err := os.Getwd()
		if err != nil {
			return errors.Wrap(err, "get working dir")
		}
		outputDir := filepath.Join(cwd, config.Output, config.Target.Go.PackageName)
		logger = logger.With(log.String("outputDir", outputDir))
		logger.Debug("ensuring output dir is clean")
		if _, err := os.Stat(outputDir); err == nil {
			if err := os.RemoveAll(outputDir); err != nil {
				return errors.Wrapf(err, "clean output dir %q", outputDir)
			}
		}
		if err := os.MkdirAll(outputDir, 0755); err != nil {
			return errors.Wrap(err, "create output dir")
		}
		logger.Debug("copying to output dir")
		if err := cp.Copy(srcDir, outputDir); err != nil {
			return errors.Wrap(err, "copy generated Go module")
		}

		return nil
	},
}

// pruneResources removes the resource directories that `cdktn get` wrote to
// srcDir whose Go package name is not in allow, and drops their exports from
// the provider's index files, so jsii compiles only the allowed resources.
func pruneResources(srcDir string, allow []string) error {
	keep := map[string]bool{"provider": true}
	for _, r := range allow {
		keep[r] = true
	}
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return errors.Wrap(err, "read src dir")
	}
	removed := map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pkg := strings.ReplaceAll(e.Name(), "-", "")
		if keep[pkg] {
			delete(keep, pkg)
			continue
		}
		if err := os.RemoveAll(filepath.Join(srcDir, e.Name())); err != nil {
			return errors.Wrapf(err, "remove %q", e.Name())
		}
		removed[e.Name()] = true
	}
	if len(keep) > 0 {
		var missing []string
		for r := range keep {
			missing = append(missing, r)
		}
		sort.Strings(missing)
		return errors.Errorf("resources not found in provider: %s", strings.Join(missing, ", "))
	}
	for _, index := range []string{"index.ts", "lazy-index.ts"} {
		path := filepath.Join(srcDir, index)
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		} else if err != nil {
			return errors.Wrapf(err, "read %q", index)
		}
		var lines []string
		for _, line := range strings.Split(string(b), "\n") {
			if _, rest, ok := strings.Cut(line, "'./"); ok {
				dir, _, _ := strings.Cut(rest, "/")
				dir, _, _ = strings.Cut(dir, "'")
				if removed[dir] {
					continue
				}
			}
			lines = append(lines, line)
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0644); err != nil {
			return errors.Wrapf(err, "write %q", index)
		}
	}
	return nil
}

type nodeEnv struct {
	binDir  string
	version string
}

// resolveNodeEnv asks node where its real binary lives (process.execPath) and
// reports its version. Using process.execPath works for any install layout
// (asdf/nvm/fnm/volta/brew/system) because node reports its own absolute path
// even when invoked via a version-manager shim. npm is colocated with node in
// all common layouts.
func resolveNodeEnv(ctx context.Context) (nodeEnv, error) {
	out, err := run.Cmd(ctx, "node", "-e", "process.stdout.write(process.execPath)").Run().String()
	if err != nil {
		return nodeEnv{}, errors.Wrap(err, "exec node to resolve execPath")
	}
	execPath := strings.TrimSpace(out)
	if execPath == "" {
		return nodeEnv{}, errors.New("node returned empty execPath")
	}
	version, err := run.Cmd(ctx, execPath, "--version").Run().String()
	if err != nil {
		return nodeEnv{}, errors.Wrap(err, "get node version")
	}
	return nodeEnv{
		binDir:  filepath.Dir(execPath),
		version: strings.TrimSpace(version),
	}, nil
}

func Last[E any](s []E) (E, bool) {
	if len(s) == 0 {
		var zero E
		return zero, false
	}
	return s[len(s)-1], true
}

type cdktnDependencies struct {
	Jsii       string
	JsiiPacmak string
	Constructs string
	Cdktn      string
}

func fetchCdktnDependencies(ctx context.Context, version string) (*cdktnDependencies, error) {
	npmAPIURL := fmt.Sprintf("https://registry.npmjs.org/cdktn/%s", version)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, npmAPIURL, nil)
	if err != nil {
		return nil, errors.Wrap(err, "create request to fetch CDK-Terrain version from registry")
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.Wrap(err, "fetch CDK-Terrain version from registry")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.Errorf("fetch CDK-Terrain version from registry failed with status code %d", response.StatusCode)
	}

	var resp struct {
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if err := json.NewDecoder(response.Body).Decode(&resp); err != nil {
		return nil, errors.Wrap(err, "decode CDK-Terrain version response")
	}

	deps := &cdktnDependencies{}
	if v, ok := resp.DevDependencies["jsii"]; ok {
		deps.Jsii = v
	} else {
		return nil, errors.New("jsii version not found")
	}
	if v, ok := resp.DevDependencies["jsii-pacmak"]; ok {
		deps.JsiiPacmak = v
	} else {
		return nil, errors.New("jsii-pacmak version not found")
	}
	if v, ok := resp.DevDependencies["constructs"]; ok {
		deps.Constructs = v
	} else {
		return nil, errors.New("constructs version not found")
	}
	return deps, nil
}

func fetchCdktnGoDependencies(ctx context.Context, version string) (map[string]string, error) {
	// pkg.go.dev has no public API that can provide such information
	// https://github.com/golang/go/issues/36785
	//
	// https://api.deps.dev/v3alpha/systems/go/packages/%s/versions/v%s:dependencies
	// also removed the go dep graph endpoint
	// https://github.com/google/deps.dev/issues/265
	//
	// hence, we have to parse the information ourself, and we only care about direct deps.
	goModURL := fmt.Sprintf(
		"https://raw.githubusercontent.com/open-constructs/cdk-terrain-go/refs/tags/cdktn/v%s/cdktn/go.mod", version)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, goModURL, nil)
	if err != nil {
		return nil, errors.Wrap(err, "create request to fetch open-constructs/cdk-terrain-go/cdktn go.mod")
	}
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.Wrap(err, "fetch open-constructs/cdk-terrain-go/cdktn go.mod")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.Errorf("fetch open-constructs/cdk-terrain-go/cdktn go.mod failed with status code %d", response.StatusCode)
	}

	var buf bytes.Buffer
	_, err = buf.ReadFrom(response.Body)
	if err != nil {
		return nil, errors.Wrap(err, "read open-constructs/cdk-terrain-go/cdktn go.mod content")
	}
	modFile, err := modfile.Parse("go.mod", buf.Bytes(), nil)
	if err != nil {
		return nil, errors.Wrap(err, "parse go.mod")
	}

	deps := make(map[string]string)
	if modFile.Module != nil {
		deps[modFile.Module.Mod.Path] = "v" + version
	}
	for _, require := range modFile.Require {
		if !require.Indirect {
			deps[require.Mod.Path] = require.Mod.Version
		}
	}
	return deps, nil
}

func pinCdktnGoDependencies(ctx context.Context, version string, path string) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return errors.Wrap(err, "read go.mod file")
	}
	modFile, err := modfile.Parse("go.mod", b, nil)
	if err != nil {
		return errors.Wrap(err, "parse go.mod file")
	}

	deps, err := fetchCdktnGoDependencies(ctx, version)
	if err != nil {
		return errors.Wrap(err, "fetch CDK-Terrain Go dependencies")
	}

	var requires []*modfile.Require
	for n, v := range deps {
		requires = append(requires, &modfile.Require{
			Mod: module.Version{
				Path:    n,
				Version: v,
			},
		})
	}
	modFile.SetRequire(requires)

	out, err := modFile.Format()
	if err != nil {
		return errors.Wrap(err, "format go.mod file")
	}
	if err := os.WriteFile(path, out, 0644); err != nil {
		return errors.Wrap(err, "write go.mod file")
	}
	return nil
}
