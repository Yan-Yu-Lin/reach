package main

import (
	"crypto/rand"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"aead.dev/minisign"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "reach-release: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	switch args[0] {
	case "manifest":
		return manifestCommand(args[1:])
	case "sign":
		return signCommand(args[1:])
	case "verify":
		return verifyCommand(args[1:])
	case "keygen":
		return keygenCommand(args[1:])
	case "pins":
		return pinsCommand(args[1:])
	case "render-setup":
		return renderSetupCommand(args[1:])
	case "help", "--help", "-h":
		usage()
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

type releaseManifest struct {
	Schema    int                     `json:"schema"`
	Project   string                  `json:"project"`
	Version   string                  `json:"version"`
	Sequence  int64                   `json:"sequence,omitempty"`
	GitCommit string                  `json:"git_commit,omitempty"`
	CreatedAt string                  `json:"created_at"`
	Assets    map[string]releaseAsset `json:"assets"`
}

type releaseAsset struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type releaseTarget struct {
	Name   string
	GOOS   string
	GOARCH string
	GOARM  string
}

var releaseTargets = []releaseTarget{
	{Name: "reach-agent_linux_amd64", GOOS: "linux", GOARCH: "amd64"},
	{Name: "reach-agent_linux_arm64", GOOS: "linux", GOARCH: "arm64"},
	{Name: "reach-agent_linux_386", GOOS: "linux", GOARCH: "386"},
	{Name: "reach-agent_linux_armv6", GOOS: "linux", GOARCH: "arm", GOARM: "6"},
	{Name: "reach-agent_linux_armv7", GOOS: "linux", GOARCH: "arm", GOARM: "7"},
	{Name: "reach-agent_darwin_amd64", GOOS: "darwin", GOARCH: "amd64"},
	{Name: "reach-agent_darwin_arm64", GOOS: "darwin", GOARCH: "arm64"},
}

// Windows agents are not released while Windows enrollment is paused (the
// Windows authorized_keys writer has not been verified on a real host).
// Windows agents never self-update, so existing ones are unaffected.

func manifestCommand(args []string) error {
	fs := flag.NewFlagSet("manifest", flag.ContinueOnError)
	dir := fs.String("dir", ".", "directory containing release assets")
	version := fs.String("version", "", "release version")
	commit := fs.String("commit", "", "git commit")
	sequence := fs.Int64("sequence", 0, "monotonic release sequence in Unix seconds (default: current time)")
	outPath := fs.String("out", "", "manifest output path (default: DIR/manifest.json)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *version == "" {
		return fmt.Errorf("--version is required")
	}
	// Sequence shares the Unix-seconds space with the created_at fallback of
	// older manifests (see minReleaseSequence in cmd/reach-agent).
	seq := *sequence
	if seq == 0 {
		seq = time.Now().UTC().Unix()
	}
	if seq < 1_000_000_000 {
		return fmt.Errorf("--sequence must be Unix seconds (>= 1000000000), got %d", seq)
	}
	if *outPath == "" {
		*outPath = filepath.Join(*dir, "manifest.json")
	}
	assets := map[string]releaseAsset{}
	for _, target := range releaseTargets {
		name := target.Name
		path := filepath.Join(*dir, name)
		st, err := os.Stat(path)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		assets[name] = releaseAsset{SHA256: hex.EncodeToString(sum[:]), Size: st.Size()}
	}
	manifest := releaseManifest{Schema: 1, Project: "reach-agent", Version: *version, Sequence: seq, GitCommit: *commit, CreatedAt: nowUTC(), Assets: assets}
	b, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.WriteFile(*outPath, b, 0o644); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n", *outPath)
	return nil
}

func signCommand(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ContinueOnError)
	keyPath := fs.String("key", defaultReleaseKeyPath(), "minisign private key path")
	passwordFile := fs.String("password-file", "", "file containing the minisign private key password")
	passwordEnv := fs.String("password-env", "REACH_RELEASE_KEY_PASSWORD", "environment variable containing the minisign private key password")
	manifestPath := fs.String("manifest", "", "manifest.json path to sign")
	outPath := fs.String("out", "", "signature output path (default: manifest.json.minisig)")
	trustedComment := fs.String("trusted-comment", "", "trusted minisign comment")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *manifestPath == "" {
		return fmt.Errorf("--manifest is required")
	}
	if *outPath == "" {
		*outPath = *manifestPath + ".minisig"
	}
	password, err := releaseKeyPassword(*passwordFile, *passwordEnv)
	if err != nil {
		return err
	}
	privateKey, err := minisign.PrivateKeyFromFile(password, *keyPath)
	if err != nil {
		return fmt.Errorf("read private key: %w", err)
	}
	manifest, err := os.ReadFile(*manifestPath)
	if err != nil {
		return err
	}
	comment := *trustedComment
	if comment == "" {
		sum := sha256.Sum256(manifest)
		comment = "reach-agent release manifest sha256=" + hex.EncodeToString(sum[:])
	}
	sig := minisign.SignWithComments(privateKey, manifest, comment, "untrusted comment: Reach release manifest signature")
	if err := os.WriteFile(*outPath, sig, 0o644); err != nil {
		return err
	}
	fmt.Printf("signed %s -> %s\n", *manifestPath, *outPath)
	return nil
}

func verifyCommand(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	manifestPath := fs.String("manifest", "", "manifest.json path")
	signaturePath := fs.String("signature", "", "manifest signature path (default: manifest.json.minisig)")
	artifactsDir := fs.String("artifacts-dir", "", "verify release binaries in this directory")
	goVersion := fs.String("go-version", "", "require every release binary to be built with exactly this Go version (e.g. go1.26.1)")
	publicKeyText := fs.String("public-key", "RWQ+MT09E8yd1V1tf3J3NI3Eb7L9DgMgNrN4SiqdrTs1Y2C61++bpyYY", "trusted minisign public key")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *manifestPath == "" {
		return fmt.Errorf("--manifest is required")
	}
	if *signaturePath == "" {
		*signaturePath = *manifestPath + ".minisig"
	}
	manifest, err := os.ReadFile(*manifestPath)
	if err != nil {
		return err
	}
	signature, err := os.ReadFile(*signaturePath)
	if err != nil {
		return err
	}
	var publicKey minisign.PublicKey
	if err := publicKey.UnmarshalText([]byte(strings.TrimSpace(*publicKeyText))); err != nil {
		return fmt.Errorf("parse public key: %w", err)
	}
	if !minisign.Verify(publicKey, manifest, signature) {
		return fmt.Errorf("release manifest signature verification failed")
	}
	if *artifactsDir != "" {
		var parsed releaseManifest
		if err := json.Unmarshal(manifest, &parsed); err != nil {
			return fmt.Errorf("parse release manifest: %w", err)
		}
		if parsed.GitCommit == "" {
			return fmt.Errorf("release manifest is missing git_commit")
		}
		for _, target := range releaseTargets {
			asset, ok := parsed.Assets[target.Name]
			if !ok {
				return fmt.Errorf("release manifest is missing %s", target.Name)
			}
			if err := verifyReleaseBinary(filepath.Join(*artifactsDir, target.Name), target, asset, parsed.GitCommit, *goVersion); err != nil {
				return err
			}
		}
	}
	fmt.Printf("verified %s\n", *manifestPath)
	return nil
}

func verifyReleaseBinary(path string, target releaseTarget, asset releaseAsset, commit, goVersion string) error {
	binary, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read %s: %w", target.Name, err)
	}
	sum := sha256.Sum256(binary)
	if hex.EncodeToString(sum[:]) != asset.SHA256 || int64(len(binary)) != asset.Size {
		return fmt.Errorf("%s does not match signed manifest checksum or size", target.Name)
	}
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return fmt.Errorf("inspect %s build info: %w", target.Name, err)
	}
	if goVersion != "" && info.GoVersion != goVersion {
		return fmt.Errorf("%s was built with %s, want %s", target.Name, info.GoVersion, goVersion)
	}
	if info.Path != "reach/cmd/reach-agent" {
		return fmt.Errorf("%s contains unexpected Go package %q", target.Name, info.Path)
	}
	settings := make(map[string]string, len(info.Settings))
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	if settings["GOOS"] != target.GOOS || settings["GOARCH"] != target.GOARCH {
		return fmt.Errorf("%s target is %s/%s, want %s/%s", target.Name, settings["GOOS"], settings["GOARCH"], target.GOOS, target.GOARCH)
	}
	if target.GOARM != "" && settings["GOARM"] != target.GOARM {
		return fmt.Errorf("%s GOARM is %q, want %q", target.Name, settings["GOARM"], target.GOARM)
	}
	if settings["vcs.revision"] != commit {
		return fmt.Errorf("%s vcs.revision is %q, want %q", target.Name, settings["vcs.revision"], commit)
	}
	if settings["vcs.modified"] == "true" {
		return fmt.Errorf("%s was built from a modified worktree", target.Name)
	}
	return nil
}

// pinsCommand prints "asset=sha256 ..." for embedding in setup scripts.
func pinsCommand(args []string) error {
	fs := flag.NewFlagSet("pins", flag.ContinueOnError)
	manifestPath := fs.String("manifest", "", "verified manifest.json")
	if err := fs.Parse(args); err != nil {
		return err
	}
	b, err := os.ReadFile(*manifestPath)
	if err != nil {
		return err
	}
	var m releaseManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	pins, err := releasePins(m)
	if err != nil {
		return err
	}
	fmt.Println(pins)
	return nil
}

// releasePins returns "asset=sha256 ..." from a manifest.
func releasePins(m releaseManifest) (string, error) {
	var pins []string
	for _, target := range releaseTargets {
		a, ok := m.Assets[target.Name]
		if !ok || len(a.SHA256) != 64 {
			return "", fmt.Errorf("manifest has no valid hash for %s", target.Name)
		}
		if _, err := hex.DecodeString(a.SHA256); err != nil {
			return "", fmt.Errorf("invalid hash for %s", target.Name)
		}
		pins = append(pins, target.Name+"="+strings.ToLower(a.SHA256))
	}
	return strings.Join(pins, " "), nil
}

var (
	renderVersionRE = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,127}$`)
	renderAPIURLRE  = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$`)
)

// renderSetupScripts fills the release version, API URL and pinned agent
// hashes into setup.sh / setup.ps1. It is deterministic, so the operator's
// Mac and the hub render byte-identical scripts from the same signed
// manifest; the hub refuses to publish if its copy differs, and the same
// bytes are published on GitHub as the independent install origin
// (daybreak P2-F).
func renderSetupScripts(m releaseManifest, apiURL string, setupSH, setupPS1 []byte) (sh, ps1 []byte, err error) {
	if !renderVersionRE.MatchString(m.Version) {
		return nil, nil, fmt.Errorf("unsafe version %q", m.Version)
	}
	apiURL = strings.TrimRight(apiURL, "/")
	if !renderAPIURLRE.MatchString(apiURL) || apiURL == "https://tunnels.your-domain.example" {
		return nil, nil, fmt.Errorf("API URL must be a real https URL: %q", apiURL)
	}
	pins, err := releasePins(m)
	if err != nil {
		return nil, nil, err
	}
	replaceLine := func(text, prefix, line string) (string, error) {
		lines := strings.Split(text, "\n")
		n := 0
		for i, l := range lines {
			if strings.HasPrefix(l, prefix) {
				lines[i] = line
				n++
			}
		}
		if n != 1 {
			return "", fmt.Errorf("expected exactly one line starting with %q, found %d", prefix, n)
		}
		return strings.Join(lines, "\n"), nil
	}
	t := string(setupSH)
	for _, r := range [][2]string{
		{"REACH_AGENT_VERSION=", `REACH_AGENT_VERSION="${REACH_AGENT_VERSION:-` + m.Version + `}"`},
		{"API_URL=", `API_URL="${REACH_API_URL:-` + apiURL + `}"`},
		{"REACH_PINNED_VERSION=", `REACH_PINNED_VERSION="` + m.Version + `"`},
		{"REACH_PINNED_SHA256S=", `REACH_PINNED_SHA256S="` + pins + `"`},
	} {
		if t, err = replaceLine(t, r[0], r[1]); err != nil {
			return nil, nil, fmt.Errorf("setup.sh: %w", err)
		}
	}
	t = strings.ReplaceAll(t, "https://tunnels.your-domain.example", apiURL)
	p := string(setupPS1)
	if !strings.Contains(p, `"https://tunnels.your-domain.example"`) || !strings.Contains(p, `"0.1.0-alpha"`) {
		return nil, nil, fmt.Errorf("setup.ps1: placeholders not found")
	}
	p = strings.ReplaceAll(p, `"https://tunnels.your-domain.example"`, `"`+apiURL+`"`)
	p = strings.ReplaceAll(p, `"0.1.0-alpha"`, `"`+m.Version+`"`)
	for _, r := range [][2]string{
		{"$ReachPinnedVersion = ", "$ReachPinnedVersion = '" + m.Version + "'"},
		{"$ReachPinnedSha256s = ", "$ReachPinnedSha256s = '" + pins + "'"},
	} {
		if p, err = replaceLine(p, r[0], r[1]); err != nil {
			return nil, nil, fmt.Errorf("setup.ps1: %w", err)
		}
	}
	return []byte(t), []byte(p), nil
}

func renderSetupCommand(args []string) error {
	fs := flag.NewFlagSet("render-setup", flag.ContinueOnError)
	manifestPath := fs.String("manifest", "", "verified manifest.json")
	apiURL := fs.String("api-url", "", "public Reach API URL baked into the scripts")
	setupSH := fs.String("setup-sh", "setup.sh", "setup.sh template")
	setupPS1 := fs.String("setup-ps1", "setup.ps1", "setup.ps1 template")
	outDir := fs.String("out-dir", "", "directory for the rendered setup.sh and setup.ps1")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *manifestPath == "" || *outDir == "" {
		return fmt.Errorf("--manifest and --out-dir are required")
	}
	b, err := os.ReadFile(*manifestPath)
	if err != nil {
		return err
	}
	var m releaseManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	shIn, err := os.ReadFile(*setupSH)
	if err != nil {
		return err
	}
	psIn, err := os.ReadFile(*setupPS1)
	if err != nil {
		return err
	}
	sh, ps1, err := renderSetupScripts(m, *apiURL, shIn, psIn)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*outDir, "setup.sh"), sh, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*outDir, "setup.ps1"), ps1, 0o644); err != nil {
		return err
	}
	fmt.Printf("rendered setup.sh and setup.ps1 for %s (%s) in %s\n", m.Version, *apiURL, *outDir)
	return nil
}

func keygenCommand(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	keyPath := fs.String("key", defaultReleaseKeyPath(), "minisign private key path")
	pubPath := fs.String("pub", "", "public key output path")
	passwordFile := fs.String("password-file", "", "password file to create")
	force := fs.Bool("force", false, "overwrite existing key files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *pubPath == "" {
		*pubPath = strings.TrimSuffix(*keyPath, filepath.Ext(*keyPath)) + ".pub"
	}
	for _, p := range []string{*keyPath, *pubPath, *passwordFile} {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil && !*force {
			return fmt.Errorf("%s already exists; use --force to overwrite", p)
		}
	}
	publicKey, privateKey, err := minisign.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	password := ""
	if *passwordFile != "" {
		passwordRaw := make([]byte, 32)
		if _, err := rand.Read(passwordRaw); err != nil {
			return err
		}
		password = base64.RawStdEncoding.EncodeToString(passwordRaw)
	}
	privateKeyText, err := privateKey.MarshalText()
	if err != nil {
		return err
	}
	if password != "" {
		privateKeyText, err = minisign.EncryptKey(password, privateKey)
		if err != nil {
			return err
		}
	}
	publicKeyText, err := publicKey.MarshalText()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*keyPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(*keyPath, privateKeyText, 0o600); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*pubPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(*pubPath, publicKeyText, 0o644); err != nil {
		return err
	}
	if *passwordFile != "" {
		if err := os.MkdirAll(filepath.Dir(*passwordFile), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(*passwordFile, []byte(password+"\n"), 0o600); err != nil {
			return err
		}
	}
	fmt.Printf("public key: %s\n", publicKey.String())
	fmt.Printf("private key: %s\n", *keyPath)
	if *passwordFile != "" {
		fmt.Printf("password file: %s\n", *passwordFile)
	}
	return nil
}

func nowUTC() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func releaseKeyPassword(passwordFile, passwordEnv string) (string, error) {
	if passwordFile != "" {
		b, err := os.ReadFile(passwordFile)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	if passwordEnv != "" {
		return os.Getenv(passwordEnv), nil
	}
	return "", nil
}

func defaultReleaseKeyPath() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".minisign", "reach-release.key")
	}
	return "reach-release.key"
}

func usage() {
	fmt.Print(`Reach release helper

Usage:
  reach-release manifest --dir DIR --version VERSION [--commit COMMIT]
  reach-release sign --manifest manifest.json [--key ~/.minisign/reach-release.key] [--password-file FILE]
  reach-release verify --manifest manifest.json [--signature manifest.json.minisig] [--artifacts-dir DIR] [--go-version goX.Y.Z] [--public-key KEY]
  reach-release pins --manifest manifest.json
  reach-release render-setup --manifest manifest.json --api-url URL --out-dir DIR [--setup-sh setup.sh] [--setup-ps1 setup.ps1]
  reach-release keygen [--key ~/.minisign/reach-release.key] [--pub ~/.minisign/reach-release.pub] [--password-file FILE]
`)
}
