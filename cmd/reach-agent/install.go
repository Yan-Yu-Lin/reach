package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	osuser "os/user"
	"path/filepath"
	"reach/internal/safehttp"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

const publicRepoURL = "https://github.com/Yan-Yu-Lin/reach"

type installOptions struct {
	APIURL      string
	Name        string
	Token       string
	TargetUser  string
	Transport   string
	Yes         bool
	InstallMode string
	ConfigDir   string
	DataDir     string
	AgentPath   string
	// InstallOpenSSH (Windows system mode only) allows installing and
	// enabling the Windows OpenSSH Server, which listens on every
	// interface. Off by default (daybreak P1-5).
	InstallOpenSSH bool
}

type registerResponse struct {
	Status              string `json:"status"`
	RequestID           string `json:"request_id"`
	ClientSecret        string `json:"client_secret"`
	SetupToken          string `json:"setup_token"`
	SetupTokenExpiresAt string `json:"setup_token_expires_at"`
}

type provisionResponse struct {
	Machine        machineInfo            `json:"machine"`
	Tunnel         tunnelInfo             `json:"tunnel"`
	Hub            hubInfo                `json:"hub"`
	AgentToken     string                 `json:"agent_token"`
	AdminPubkeys   []adminPubkey          `json:"admin_pubkeys"`
	HubHostKeys    []string               `json:"hub_host_keys"`
	LegacyHostKeys []string               `json:"jason_host_keys"`
	WebSocket      *websocketTunnelConfig `json:"websocket_tunnel"`
}

type machineInfo struct {
	ID        string `json:"id"`
	Slug      string `json:"slug"`
	ExpiresAt string `json:"expires_at"`
}

type tunnelInfo struct {
	RemotePort int    `json:"remote_port"`
	UnixUser   string `json:"unix_user"`
}

type hubInfo struct {
	PublicHost string `json:"public_host"`
	SSHPort    int    `json:"ssh_port"`
	APIURL     string `json:"api_url"`
}

type adminPubkey struct {
	PublicKey string `json:"public_key"`
}

type websocketTunnelConfig struct {
	Enabled    bool                       `json:"enabled"`
	Carrier    string                     `json:"carrier"`
	URL        string                     `json:"url"`
	PathPrefix string                     `json:"path_prefix"`
	Binaries   map[string]websocketBinary `json:"binaries"`
}

type websocketBinary struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
}

type localSSHPlan struct {
	Mode          string
	LocalPort     int
	AuthFile      string
	UserSSHD      bool
	InternalSSHD  bool
	SSHDBinary    string
	SSHDConfig    string
	SSHDLog       string
	HostKeyPath   string
	HostKeyType   string
	ClientOptions []string
	// RunAs is the account internal-sshd sessions run as when the agent is
	// root (system install); empty means the agent's own user.
	RunAs string
}

func installCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	opt := installOptions{}
	fs.StringVar(&opt.APIURL, "api-url", envDefault("REACH_API_URL", "https://tunnels.your-domain.example"), "Reach API URL")
	fs.StringVar(&opt.Name, "name", "", "machine name / SSH alias")
	fs.StringVar(&opt.Token, "token", "", "god/invite code; empty requests approval")
	fs.StringVar(&opt.Token, "god-code", "", "alias for --token")
	fs.StringVar(&opt.TargetUser, "target-user", "", "local user the operator should SSH as")
	fs.StringVar(&opt.Transport, "transport", envDefault("REACH_TRANSPORT", "auto"), "auto, direct, or websocket")
	fs.StringVar(&opt.InstallMode, "mode", "auto", "install mode: auto, system, or user")
	fs.BoolVar(&opt.Yes, "yes", false, "non-interactive defaults")
	fs.BoolVar(&opt.Yes, "y", false, "non-interactive defaults")
	fs.StringVar(&opt.ConfigDir, "config-dir", "", "config directory")
	fs.StringVar(&opt.DataDir, "data-dir", "", "data directory")
	fs.StringVar(&opt.AgentPath, "agent-path", "", "path to reach-agent binary for service ExecStart")
	fs.BoolVar(&opt.InstallOpenSSH, "install-openssh", false, "Windows system install: install/enable Windows OpenSSH Server if missing (opens port 22 on all interfaces)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
	default:
		return fmt.Errorf("reach-agent install currently supports Linux, macOS, and Windows only (got %s)", runtime.GOOS)
	}
	if opt.InstallMode == "auto" {
		opt.InstallMode = defaultInstallMode()
	}
	switch opt.InstallMode {
	case "system":
		if !canManageSystemInstall() {
			if runtime.GOOS == "windows" {
				return fmt.Errorf("Windows system install needs an elevated Administrator PowerShell")
			}
			return fmt.Errorf("system install needs root; use --mode user or rerun via sudo")
		}
	case "user":
	default:
		return fmt.Errorf("--mode must be auto, system, or user")
	}
	applyModeDefaults(&opt)
	switch opt.Transport {
	case "auto", "direct", "websocket":
	default:
		return fmt.Errorf("--transport must be auto, direct, or websocket")
	}
	if err := validateAPIURL(opt.APIURL); err != nil {
		return err
	}
	if opt.Name == "" {
		opt.Name = hostnameDefault()
	}
	if opt.TargetUser == "" {
		opt.TargetUser = defaultTargetUser()
	}
	if !opt.Yes {
		var err error
		opt.Name, err = promptDefault("Machine name / SSH alias", opt.Name, false)
		if err != nil {
			return err
		}
		opt.TargetUser, err = promptDefault("Local user the operator should SSH as", opt.TargetUser, false)
		if err != nil {
			return err
		}
		if opt.Token == "" {
			opt.Token, err = promptDefault("Reach auth code (leave empty to request operator approval)", "", true)
			if err != nil {
				return err
			}
		}
	}
	if err := validateTargetUserLocal(opt.TargetUser); err != nil {
		return err
	}
	targetHome, err := userHome(opt.TargetUser)
	if err != nil {
		return err
	}
	if opt.InstallMode == "user" && opt.TargetUser != currentUsername() {
		return fmt.Errorf("user-mode install can only configure the current user (%s), not %s", currentUsername(), opt.TargetUser)
	}
	if err := os.MkdirAll(opt.ConfigDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(opt.DataDir, 0o700); err != nil {
		return err
	}
	if runtime.GOOS == "windows" && opt.InstallMode == "system" {
		if err := ensureWindowsOpenSSHServer(ctx, opt.InstallOpenSSH); err != nil {
			return err
		}
	}
	sshCompat := detectSSHCompatibility(ctx)
	fmt.Printf("[reach] local SSH: %s; tunnel key=%s\n", firstNonEmpty(sshCompat.ClientVersion, "unknown"), sshCompat.TunnelKeyType)
	plan, err := prepareLocalSSH(ctx, opt, targetHome, sshCompat)
	if err != nil {
		return err
	}

	fmt.Printf("[reach] registering %s with %s\n", opt.Name, opt.APIURL)
	reg, err := registerAndWait(ctx, opt, plan)
	if err != nil {
		return err
	}
	keyPath := filepath.Join(opt.DataDir, "tunnel_key")
	if err := ensureTunnelKey(ctx, keyPath, opt.Name, sshCompat); err != nil {
		return err
	}
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return err
	}

	prov, err := provision(ctx, opt, reg, strings.TrimSpace(string(pub)), plan)
	if err != nil {
		return err
	}
	if prov.AgentToken == "" {
		return fmt.Errorf("provision response did not include agent_token; update reachd first")
	}
	hostKeys := prov.HubHostKeys
	if len(hostKeys) == 0 {
		hostKeys = prov.LegacyHostKeys
	}
	if err := writeKnownHosts(filepath.Join(opt.ConfigDir, "known_hosts"), hostKeys, sshCompat); err != nil {
		return err
	}
	supportedAdminKeyTypes := sshCompat.SupportedAuthorizedKeyTypes
	if plan.InternalSSHD {
		supportedAdminKeyTypes = internalSSHDSupportedKeyTypes
	}
	if err := installAdminKeys(plan.AuthFile, opt.TargetUser, prov, opt.InstallMode == "system" && plan.Mode != "user-sshd" && !plan.InternalSSHD, supportedAdminKeyTypes, plan.InternalSSHD, plan.RunAs); err != nil {
		return err
	}
	wsPath := ""
	if prov.WebSocket != nil && prov.WebSocket.Enabled && opt.Transport != "direct" {
		carrier := prov.WebSocket.Carrier
		if carrier == "" || carrier == "reach" {
			wsPath = opt.AgentPath
			if st, err := os.Stat(wsPath); err != nil || st.IsDir() {
				if exe, exeErr := os.Executable(); exeErr == nil {
					wsPath = exe
				}
			}
		} else if carrier == "wstunnel" {
			wsPath = filepath.Join(opt.DataDir, "wstunnel")
			if err := installWSTunnel(ctx, opt.APIURL, wsPath, prov.WebSocket); err != nil {
				return err
			}
		} else {
			return fmt.Errorf("unsupported websocket carrier %q", carrier)
		}
	}
	cfgPath := filepath.Join(opt.ConfigDir, "agent.yaml")
	cfg := buildAgentConfig(opt, prov, keyPath, filepath.Join(opt.ConfigDir, "known_hosts"), wsPath, plan, sshCompat)
	if err := writeYAML0600(cfgPath, cfg); err != nil {
		return err
	}
	persistenceBackend, err := installPersistence(ctx, opt, cfgPath)
	if err != nil {
		return err
	}
	writeInstallEnv(opt, prov, cfgPath, plan)
	if err := writeReachInfo(opt, prov, cfgPath, plan, wsPath, persistenceBackend); err != nil {
		fmt.Printf("[reach warning] could not write transparency info file: %v\n", err)
	}
	localSummary := plan.Mode
	if plan.InternalSSHD {
		localSummary += " (shell only; no sftp; loopback-only)"
	}
	fmt.Printf("\n✅ Reach agent installed.\n\n  Machine ID: %s\n  SSH alias:  %s\n  Hub port:   %d\n  Transport:  %s\n  Local SSH:  %s\n  Source code: %s\n\nThe operator can now run: ssh %s\n", prov.Machine.ID, prov.Machine.Slug, prov.Tunnel.RemotePort, opt.Transport, localSummary, publicRepoURL, prov.Machine.Slug)
	return nil
}

func defaultInstallMode() string {
	if runtime.GOOS == "windows" {
		if windowsIsElevated() {
			return "system"
		}
		return "user"
	}
	if os.Geteuid() == 0 {
		return "system"
	}
	return "user"
}

func canManageSystemInstall() bool {
	if runtime.GOOS == "windows" {
		return windowsIsElevated()
	}
	return os.Geteuid() == 0
}

func applyModeDefaults(opt *installOptions) {
	if runtime.GOOS == "windows" {
		applyWindowsModeDefaults(opt)
		return
	}
	if opt.InstallMode == "system" {
		if opt.ConfigDir == "" {
			opt.ConfigDir = "/etc/reach"
		}
		if opt.DataDir == "" {
			opt.DataDir = "/var/lib/reach"
		}
		if opt.AgentPath == "" {
			opt.AgentPath = "/opt/reach/reach-agent"
		}
		return
	}
	home, _ := os.UserHomeDir()
	if opt.ConfigDir == "" {
		opt.ConfigDir = filepath.Join(home, ".config", "reach")
	}
	if opt.DataDir == "" {
		opt.DataDir = filepath.Join(home, ".local", "share", "reach")
	}
	if opt.AgentPath == "" {
		opt.AgentPath = filepath.Join(home, ".local", "bin", "reach-agent")
	}
}

func envDefault(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func hostnameDefault() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return normalizeSlug(h)
	}
	return runtime.GOOS
}

func defaultTargetUser() string {
	if runtime.GOOS == "windows" {
		return windowsCurrentUsername()
	}
	if os.Geteuid() == 0 {
		if u := os.Getenv("SUDO_USER"); u != "" && u != "root" {
			return u
		}
	}
	if u := currentUsername(); u != "" {
		return u
	}
	return "root"
}

func currentUsername() string {
	if runtime.GOOS == "windows" {
		return windowsCurrentUsername()
	}
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	if out, err := exec.Command("id", "-un").Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func promptDefault(label, def string, secret bool) (string, error) {
	if runtime.GOOS == "windows" {
		return promptDefaultWindows(label, def, secret)
	}
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("interactive input requires /dev/tty; pass flags or --yes")
	}
	defer f.Close()
	if def != "" {
		fmt.Fprintf(f, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(f, "%s: ", label)
	}
	if secret {
		_ = exec.Command("sh", "-c", "stty -echo < /dev/tty").Run()
		defer exec.Command("sh", "-c", "stty echo < /dev/tty").Run()
	}
	r := bufio.NewReader(f)
	line, err := r.ReadString('\n')
	if secret {
		fmt.Fprintln(f)
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		line = def
	}
	return line, nil
}

func validateTargetUserLocal(s string) error {
	if s == "" || len(s) > 128 || strings.HasPrefix(s, "-") || strings.Contains(s, ":") || strings.ContainsAny(s, "\x00\r\n\t ") {
		return fmt.Errorf("invalid target user %q", s)
	}
	return nil
}

func userHome(user string) (string, error) {
	if runtime.GOOS == "windows" {
		return windowsUserHome(user)
	}
	if u, err := osuser.Lookup(user); err == nil && u.HomeDir != "" {
		return u.HomeDir, nil
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("dscl", ".", "-read", "/Users/"+user, "NFSHomeDirectory").Output(); err == nil {
			if _, home, ok := strings.Cut(strings.TrimSpace(string(out)), ":"); ok && strings.TrimSpace(home) != "" {
				return strings.TrimSpace(home), nil
			}
		}
	}
	if _, lookErr := exec.LookPath("getent"); lookErr == nil {
		out, err := exec.Command("getent", "passwd", user).Output()
		if err == nil {
			parts := strings.Split(strings.TrimSpace(string(out)), ":")
			if len(parts) >= 6 && parts[5] != "" {
				return parts[5], nil
			}
		}
	}
	if user == currentUsername() {
		if home, homeErr := os.UserHomeDir(); homeErr == nil && home != "" {
			return home, nil
		}
	}
	return "", fmt.Errorf("could not determine home for user %q", user)
}

func prepareLocalSSH(ctx context.Context, opt installOptions, targetHome string, compat SSHCompatConfig) (localSSHPlan, error) {
	if runtime.GOOS == "windows" {
		if opt.InstallMode == "user" {
			// No admin: Windows OpenSSH Server cannot be installed or started, so
			// reach-agent serves SSH itself.
			return prepareInternalSSHD(ctx, opt, compat)
		}
		return prepareWindowsLocalSSH(ctx, opt, targetHome, compat)
	}
	if opt.InstallMode == "system" {
		// Reuse an sshd that is already running; never install or enable a
		// host-wide one (daybreak P1-5). Without one, serve SSH from the
		// agent itself on loopback, as the target user.
		if err := probeSSH(ctx, "127.0.0.1", 22, 5*time.Second); err == nil {
			warnIfSSHDWide(ctx)
			banner := sshServerBanner(ctx, "127.0.0.1", 22, 2*time.Second)
			return localSSHPlan{Mode: "system-existing", LocalPort: 22, AuthFile: filepath.Join(targetHome, ".ssh", "authorized_keys"), ClientOptions: clientOptionsForServerBanner(banner, "")}, nil
		}
		fmt.Println("[reach] no sshd answers on 127.0.0.1:22; Reach will not install or enable a host-wide sshd.")
		return prepareInternalSSHD(ctx, opt, compat)
	}
	if err := probeSSH(ctx, "127.0.0.1", 22, 3*time.Second); err == nil {
		fmt.Println("[reach] using existing system sshd on 127.0.0.1:22 (user-mode install cannot manage it if it stops)")
		banner := sshServerBanner(ctx, "127.0.0.1", 22, 2*time.Second)
		return localSSHPlan{Mode: "system-existing", LocalPort: 22, AuthFile: filepath.Join(targetHome, ".ssh", "authorized_keys"), ClientOptions: clientOptionsForServerBanner(banner, "")}, nil
	}
	bin := findSSHD()
	if bin == "" {
		return prepareInternalSSHD(ctx, opt, compat)
	}
	port, err := findFreePort(22220, 22320)
	if err != nil {
		return localSSHPlan{}, err
	}
	dir := filepath.Join(opt.DataDir, "user-sshd")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return localSSHPlan{}, err
	}
	hostKeyType := compat.UserSSHDHostKeyType
	if hostKeyType == "" {
		hostKeyType = "ssh-rsa"
	}
	hostKey := filepath.Join(dir, "ssh_host_"+keyTypeFileStem(hostKeyType)+"_key")
	if _, err := os.Stat(hostKey); errors.Is(err, os.ErrNotExist) {
		if err := generateSSHKey(ctx, hostKey, hostKeyType, "reach-user-sshd:"+normalizeSlug(opt.Name)); err != nil {
			return localSSHPlan{}, fmt.Errorf("generate user sshd host key failed: %w", err)
		}
	}
	authFile := filepath.Join(dir, "authorized_keys")
	cfgPath := filepath.Join(dir, "sshd_config")
	logPath := filepath.Join(dir, "sshd.log")
	config := fmt.Sprintf(`Port %d
ListenAddress 127.0.0.1
HostKey %s
PidFile %s
AuthorizedKeysFile %s
PasswordAuthentication no
ChallengeResponseAuthentication no
PubkeyAuthentication yes
UsePAM no
PermitRootLogin no
AllowTcpForwarding no
X11Forwarding no
PermitTunnel no
PrintLastLog no
PrintMotd no
PermitUserEnvironment no
StrictModes no
Subsystem sftp internal-sftp
LogLevel VERBOSE
`, port, hostKey, filepath.Join(dir, "sshd.pid"), authFile)
	if err := os.WriteFile(cfgPath, []byte(config), 0o600); err != nil {
		return localSSHPlan{}, err
	}
	fmt.Printf("[reach] no system sshd detected; using private user sshd on 127.0.0.1:%d\n", port)
	return localSSHPlan{Mode: "user-sshd", LocalPort: port, AuthFile: authFile, UserSSHD: true, SSHDBinary: bin, SSHDConfig: cfgPath, SSHDLog: logPath, HostKeyType: hostKeyType, ClientOptions: clientOptionsForServerBanner(compat.ClientVersion, hostKeyType)}, nil
}

func prepareInternalSSHD(_ context.Context, opt installOptions, _ SSHCompatConfig) (localSSHPlan, error) {
	port, err := findFreePort(22220, 22320)
	if err != nil {
		return localSSHPlan{}, err
	}
	dir := filepath.Join(opt.DataDir, "internal-sshd")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return localSSHPlan{}, err
	}
	hostKey := filepath.Join(dir, "host_ed25519_key")
	if err := ensureInternalHostKey(hostKey); err != nil {
		return localSSHPlan{}, fmt.Errorf("generate internal sshd host key failed: %w", err)
	}
	authFile := filepath.Join(dir, "authorized_keys")
	logPath := filepath.Join(dir, "sshd.log")
	runAs := internalSSHDRunAs(opt)
	if runAs != "" {
		// The dropped internal-sshd must be able to search this directory
		// (and only this one) to re-read authorized_keys.
		if err := shareInternalSSHDDir(dir, runAs); err != nil {
			return localSSHPlan{}, err
		}
	}
	fmt.Printf("[reach] using reach-agent internal ssh server on 127.0.0.1:%d (shell only; no sftp; loopback-only)\n", port)
	return localSSHPlan{Mode: "internal-sshd", LocalPort: port, AuthFile: authFile, InternalSSHD: true, HostKeyPath: hostKey, SSHDLog: logPath, RunAs: runAs}, nil
}

// internalSSHDRunAs: a root (system) agent must not hand operators a root
// shell through internal-sshd; sessions run as the target user instead.
//
// A target user that is root gets no run_as: the operator asked for root on
// this machine, and lookupRunAs refuses root, so every session used to be
// rejected on a root-only host without sshd (e.g. a minimal VM guest).
func internalSSHDRunAs(opt installOptions) string {
	if opt.InstallMode == "system" && runtime.GOOS != "windows" && !isRootAccount(opt.TargetUser) {
		return opt.TargetUser
	}
	return ""
}

// isRootAccount: the named account has uid 0.
func isRootAccount(name string) bool {
	if name == "" {
		return false
	}
	if name == "root" {
		return true
	}
	uid, _ := lookupUIDGID(name)
	return uid == "0"
}

func findSSHD() string {
	if p, err := exec.LookPath("sshd"); err == nil {
		return p
	}
	for _, p := range []string{"/usr/sbin/sshd", "/usr/local/sbin/sshd"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func findFreePort(start, end int) (int, error) {
	for p := start; p <= end; p++ {
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
		if err == nil {
			_ = ln.Close()
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free user sshd port in %d-%d", start, end)
}

func registerAndWait(ctx context.Context, opt installOptions, plan localSSHPlan) (registerResponse, error) {
	// Declare the alias and local SSH plan up front: reachd binds provision
	// to exactly these values, and the operator sees them when approving.
	payload := map[string]any{"name": opt.Name, "auth_code": opt.Token, "target_user": opt.TargetUser, "slug": normalizeSlug(opt.Name), "mode": plan.Mode, "local_port": plan.LocalPort, "distro": distroString(), "arch": runtime.GOARCH, "os": runtime.GOOS, "transport": opt.Transport}
	attempt := 0
	for ctx.Err() == nil {
		attempt++
		var reg registerResponse
		if err := postJSON(ctx, opt.APIURL+"/api/client/register", payload, &reg, ""); err != nil {
			return reg, err
		}
		if reg.Status != "pending" {
			return reg, nil
		}
		if attempt == 1 {
			fmt.Printf("[reach] approval requested. Waiting for an operator to approve %q in the dashboard", opt.Name)
		} else {
			fmt.Printf("\n[reach] previous approval request expired; created a fresh request and continuing to wait")
		}
		poll := map[string]string{"client_secret": reg.ClientSecret}
		for ctx.Err() == nil {
			time.Sleep(3 * time.Second)
			fmt.Print(".")
			if err := postJSON(ctx, opt.APIURL+"/api/client/register/"+reg.RequestID+"/poll", poll, &reg, ""); err != nil {
				return reg, err
			}
			switch reg.Status {
			case "approved":
				fmt.Println(" approved")
				return reg, nil
			case "pending":
				continue
			case "denied":
				return reg, fmt.Errorf("Reach request was denied")
			case "expired":
				goto nextRequest
			default:
				return reg, fmt.Errorf("unexpected registration status %q", reg.Status)
			}
		}
	nextRequest:
		continue
	}
	return registerResponse{}, ctx.Err()
}

func provision(ctx context.Context, opt installOptions, reg registerResponse, pubkey string, plan localSSHPlan) (provisionResponse, error) {
	var prov provisionResponse
	if reg.SetupToken == "" {
		return prov, fmt.Errorf("registration did not return setup_token")
	}
	payload := map[string]any{
		"request_id":   reg.RequestID,
		"setup_token":  reg.SetupToken,
		"slug":         normalizeSlug(opt.Name),
		"display_name": opt.Name,
		"target_user":  opt.TargetUser,
		"pubkey":       pubkey,
		"mode":         plan.Mode,
		"local_port":   plan.LocalPort,
		"persistence":  "reach-agent-" + opt.InstallMode,
		"distro":       distroString(),
		"arch":         runtime.GOARCH,
	}
	if err := postJSON(ctx, opt.APIURL+"/api/client/provision", payload, &prov, ""); err != nil {
		return prov, err
	}
	return prov, nil
}

func postJSON(ctx context.Context, url string, payload any, out any, bearer string) error {
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := apiClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s returned %d: %s", url, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return err
		}
	}
	return nil
}

func ensureTunnelKey(ctx context.Context, keyPath, name string, compat SSHCompatConfig) error {
	keyType := compat.TunnelKeyType
	if keyType == "" {
		keyType = "ssh-ed25519"
	}
	comment := "reach:" + normalizeSlug(name)
	if st, err := os.Stat(keyPath); err == nil && !st.IsDir() {
		if err := ensurePublicKeyForPrivateKey(keyPath, comment); err == nil {
			return nil
		} else {
			backup := fmt.Sprintf("%s.invalid.%d", keyPath, time.Now().Unix())
			_ = os.Rename(keyPath, backup)
			_ = os.Rename(keyPath+".pub", backup+".pub")
			fmt.Printf("[reach warning] existing tunnel key could not be parsed (%v); moved it to %s\n", err, backup)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return generateSSHKey(ctx, keyPath, keyType, comment)
}

func keyTypeFileStem(keyType string) string {
	switch keyType {
	case "ssh-ed25519":
		return "ed25519"
	case "ecdsa-sha2-nistp256":
		return "ecdsa"
	default:
		return "rsa"
	}
}

func writeKnownHosts(path string, keys []string, compat SSHCompatConfig) error {
	if len(keys) == 0 {
		return fmt.Errorf("API returned no hub_host_keys; refusing to install without host key pinning")
	}
	if requiresKnownHostType(compat, "ssh-rsa") && !knownHostsContainType(keys, "ssh-rsa") {
		return fmt.Errorf("local ssh requires ssh-rsa host keys, but API did not return a hub ssh-rsa host key; update reachd hub_host_keys")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strings.Join(keys, "\n")+"\n"), 0o644)
}

func requiresKnownHostType(compat SSHCompatConfig, keyType string) bool {
	for _, opt := range compat.TunnelOptions {
		if strings.HasPrefix(opt, "HostKeyAlgorithms=") && strings.Contains(opt, keyType) {
			return true
		}
	}
	return false
}

func knownHostsContainType(keys []string, keyType string) bool {
	for _, k := range keys {
		fields := strings.Fields(k)
		for _, f := range fields {
			if f == keyType {
				return true
			}
		}
	}
	return false
}

func installAdminKeys(authFile, user string, prov provisionResponse, chownFiles bool, supportedKeyTypes []string, bareKeys bool, groupReader ...string) error {
	if len(prov.AdminPubkeys) == 0 {
		return fmt.Errorf("API returned no admin public keys")
	}
	marker := "reach:" + prov.Machine.ID
	existing := ""
	current, err := readAuthorizedKeysFile(authFile)
	if err != nil {
		return err
	}
	if current != nil {
		for _, line := range strings.Split(string(current), "\n") {
			if strings.TrimSpace(line) == "" || strings.Contains(line, " "+marker) {
				continue
			}
			existing += line + "\n"
		}
	}
	var b strings.Builder
	b.WriteString(existing)
	installed := 0
	for _, k := range prov.AdminPubkeys {
		if strings.TrimSpace(k.PublicKey) == "" {
			continue
		}
		pub, err := canonicalAdminKey(k.PublicKey)
		if err != nil {
			fmt.Printf("[reach warning] skipping invalid admin key from hub: %v\n", err)
			continue
		}
		fields := strings.Fields(pub)
		if len(fields) == 0 || !keyTypeSupported(fields[0], supportedKeyTypes) {
			fmt.Printf("[reach warning] skipping admin key unsupported by local sshd: %s\n", firstField(pub))
			continue
		}
		if bareKeys {
			// internal-sshd binds loopback-only and enforces restrictions at the
			// server layer; options only add parser-compatibility risk.
			fmt.Fprintf(&b, "%s %s\n", pub, marker)
		} else {
			// Keep target-side authorized_keys options conservative. Reach targets may
			// run old OpenSSH releases (Ubuntu 18.04 ships OpenSSH 7.6), and unknown
			// authorized_keys options cause the entire key line to be ignored. In
			// particular, expiry-time is not safe to emit here. Expiry is enforced on
			// the hub tunnel account; target keys are loopback-only.
			fmt.Fprintf(&b, "from=\"127.0.0.1,::1\",no-agent-forwarding,no-X11-forwarding,no-port-forwarding %s %s\n", pub, marker)
		}
		installed++
	}
	if installed == 0 {
		serverName := "local sshd"
		advice := "Add an ssh-rsa admin key for OpenSSH 5.x targets"
		if bareKeys {
			serverName = "internal sshd"
			advice = "Add an ed25519, ECDSA P-256, or RSA admin key"
		}
		return fmt.Errorf("none of the admin public keys are supported by this %s; supported=%s. %s", serverName, strings.Join(supportedKeyTypes, ","), advice)
	}
	acct := keyFileAccount{User: user, Chown: chownFiles, Strict: chownFiles}
	if len(groupReader) > 0 {
		acct.GroupReader = groupReader[0]
	}
	if err := writeAuthorizedKeysFile(authFile, acct, []byte(b.String())); err != nil {
		return err
	}
	return applyAuthorizedKeysPermissions(authFile, user, chownFiles)
}

// installWSTunnel downloads the legacy carrier only from the Reach API this
// installer was told to use (apiURL, local config), never from an origin
// named by the hub's response (astra R4-08, daybreak round 5 N5).
func installWSTunnel(ctx context.Context, apiURL, dest string, ws *websocketTunnelConfig) error {
	key := runtimeArchKey()
	bin, ok := ws.Binaries[key]
	if !ok {
		return fmt.Errorf("no wstunnel binary for %s", key)
	}
	if bin.SHA256 == "" {
		return fmt.Errorf("wstunnel binary for %s has no sha256 pin; refusing to install it", key)
	}
	fmt.Printf("[reach] installing wstunnel carrier for %s\n", key)
	data, err := download(ctx, apiURL, bin.URL)
	if err != nil {
		return err
	}
	if bin.SHA256 != "" {
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if got != bin.SHA256 {
			return fmt.Errorf("wstunnel checksum mismatch: got %s expected %s", got, bin.SHA256)
		}
	}
	wst, err := extractTarGzFile(data, "wstunnel")
	if err != nil {
		return err
	}
	if err := os.WriteFile(dest, wst, 0o755); err != nil {
		return err
	}
	return nil
}

// download fetches a carrier binary named by the hub. The URL's own
// origin is the only one allowed (no cross-origin redirects), it must be
// https and resolve to public addresses; the caller requires a pinned
// sha256 (daybreak round 4 P2-03).
func download(ctx context.Context, apiURL, url string) ([]byte, error) {
	origin, err := safehttp.OriginOf(apiURL)
	if err != nil || apiURL == "" {
		return nil, fmt.Errorf("no configured Reach API origin for downloads")
	}
	dl := safehttp.Downloader{Origins: []string{origin}, Timeout: 5 * time.Minute}
	if err := dl.Check(url); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := downloadClientFor(dl).Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", redactURL(url), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("download %s returned HTTP %d", redactURL(url), resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 64<<20))
}

func extractTarGzFile(data []byte, base string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if filepath.Base(h.Name) == base && h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, 64<<20))
		}
	}
	return nil, fmt.Errorf("archive did not contain %s", base)
}

func runtimeArchKey() string {
	if runtime.GOOS == "windows" {
		return "windows_" + runtime.GOARCH
	}
	if runtime.GOOS == "darwin" {
		switch runtime.GOARCH {
		case "amd64":
			return "darwin_amd64"
		case "arm64":
			return "darwin_arm64"
		}
	}
	switch runtime.GOARCH {
	case "amd64":
		return "linux_amd64"
	case "arm64":
		return "linux_arm64"
	case "386":
		return "linux_386"
	case "arm":
		return "linux_armv7"
	default:
		return "linux_" + runtime.GOARCH
	}
}

func buildAgentConfig(opt installOptions, prov provisionResponse, keyPath, knownHosts, wsPath string, plan localSSHPlan, compat SSHCompatConfig) Config {
	cfg := defaultConfig()
	cfg.MachineID = prov.Machine.ID
	cfg.Slug = prov.Machine.Slug
	cfg.Tunnel.HubHost = prov.Hub.PublicHost
	cfg.Tunnel.HubSSHPort = prov.Hub.SSHPort
	cfg.Tunnel.TunnelUser = prov.Tunnel.UnixUser
	cfg.Tunnel.RemotePort = prov.Tunnel.RemotePort
	cfg.Tunnel.LocalHost = "127.0.0.1"
	cfg.Tunnel.LocalPort = plan.LocalPort
	cfg.Tunnel.KeyPath = keyPath
	cfg.Tunnel.KnownHosts = knownHosts
	cfg.Tunnel.SSHCompat = compat
	cfg.Tunnel.LogPath = filepath.Join(opt.DataDir, "tunnel.log")
	cfg.LocalSSH.Host = "127.0.0.1"
	cfg.LocalSSH.Port = plan.LocalPort
	cfg.LocalSSH.Manage = opt.InstallMode == "system" || plan.UserSSHD || plan.InternalSSHD
	cfg.LocalSSH.UserSSHD = plan.UserSSHD
	cfg.LocalSSH.InternalSSHD = plan.InternalSSHD
	cfg.LocalSSH.SSHDBinary = plan.SSHDBinary
	cfg.LocalSSH.SSHDConfig = plan.SSHDConfig
	cfg.LocalSSH.SSHDLog = plan.SSHDLog
	cfg.LocalSSH.AuthFile = plan.AuthFile
	cfg.LocalSSH.HostKeyPath = plan.HostKeyPath
	cfg.LocalSSH.RunAs = plan.RunAs
	cfg.LocalSSH.TargetUser = opt.TargetUser
	cfg.LocalSSH.ClientOptions = plan.ClientOptions
	cfg.Install.Mode = opt.InstallMode
	cfg.Install.ConfigDir = opt.ConfigDir
	cfg.Install.DataDir = opt.DataDir
	cfg.Install.AgentPath = opt.AgentPath
	cfg.Install.PersistenceBackend = persistenceBackendName(opt.InstallMode)
	cfg.Install.PersistenceQuality = "unknown"
	cfg.Install.PersistenceRebootSafe = opt.InstallMode == "system" || runtime.GOOS == "darwin"
	cfg.Updates.AllowSelfUpdate = true
	cfg.Transport.Mode = opt.Transport
	cfg.Transport.ProbeHost = prov.Hub.PublicHost
	cfg.Transport.ProbePort = prov.Hub.SSHPort
	if prov.WebSocket != nil && prov.WebSocket.Enabled && wsPath != "" {
		cfg.Transport.WebSocket.Enabled = true
		cfg.Transport.WebSocket.Carrier = firstNonEmpty(prov.WebSocket.Carrier, "reach")
		cfg.Transport.WebSocket.URL = prov.WebSocket.URL
		cfg.Transport.WebSocket.PathPrefix = prov.WebSocket.PathPrefix
		cfg.Transport.WebSocket.WSTunnelPath = wsPath
	}
	cfg.Heartbeat.Enabled = true
	cfg.Heartbeat.APIURL = opt.APIURL
	cfg.Heartbeat.Token = prov.AgentToken
	return cfg
}

func writeYAML0600(path string, v any) error {
	b, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	return nil
}

func installPersistence(ctx context.Context, opt installOptions, cfgPath string) (string, error) {
	if runtime.GOOS == "windows" {
		if opt.InstallMode == "user" {
			return installWindowsUserPersistence(ctx, opt, cfgPath)
		}
		if err := installWindowsScheduledTask(ctx, opt, cfgPath); err != nil {
			return "", err
		}
		return "Windows Scheduled Task \\Reach\\reach-agent", nil
	}
	if runtime.GOOS == "darwin" {
		if opt.InstallMode == "system" {
			if err := installLaunchDaemon(ctx, opt.AgentPath, cfgPath, opt.DataDir); err == nil {
				return "/Library/LaunchDaemons/" + launchdLabel + ".plist", nil
			} else {
				fmt.Printf("[reach warning] launchd daemon unavailable: %v\n", err)
			}
			fmt.Printf("[reach warning] no reboot-safe system persistence available; starting a detached agent for this boot only.\n")
			if err := startDetached(opt.AgentPath, cfgPath, filepath.Join(opt.DataDir, "agent.log"), filepath.Join(opt.DataDir, "reach-agent.pid")); err != nil {
				return "", err
			}
			return "detached process for this boot only", nil
		}
		if err := installLaunchAgent(ctx, opt.AgentPath, cfgPath, opt.DataDir); err == nil {
			home, _ := os.UserHomeDir()
			return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist"), nil
		} else {
			fmt.Printf("[reach warning] launchd agent unavailable: %v\n", err)
		}
		fmt.Printf("[reach warning] no login persistence available; starting a detached agent for this login only.\n")
		if err := startDetached(opt.AgentPath, cfgPath, filepath.Join(opt.DataDir, "agent.log"), filepath.Join(opt.DataDir, "reach-agent.pid")); err != nil {
			return "", err
		}
		return "detached process for this login only", nil
	}
	if opt.InstallMode == "system" {
		if err := installSystemdService(ctx, opt.AgentPath, cfgPath); err == nil {
			return "/etc/systemd/system/reach-agent.service", nil
		} else {
			fmt.Printf("[reach warning] systemd service unavailable: %v\n", err)
		}
		if err := installCron(ctx, opt.AgentPath, cfgPath, opt.DataDir); err == nil {
			return "root crontab @reboot", nil
		} else {
			fmt.Printf("[reach warning] root crontab persistence unavailable: %v\n", err)
		}
		fmt.Printf("[reach warning] no reboot-safe system persistence available; starting a detached agent for this boot only.\n")
		if err := startDetached(opt.AgentPath, cfgPath, filepath.Join(opt.DataDir, "agent.log"), filepath.Join(opt.DataDir, "reach-agent.pid")); err != nil {
			return "", err
		}
		return "detached process for this boot only", nil
	}
	if err := installUserSystemd(ctx, opt.AgentPath, cfgPath); err == nil {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, ".config", "systemd", "user", "reach-agent.service"), nil
	} else {
		fmt.Printf("[reach warning] systemd --user unavailable: %v\n", err)
	}
	if err := installCron(ctx, opt.AgentPath, cfgPath, opt.DataDir); err == nil {
		return "user crontab @reboot", nil
	} else {
		fmt.Printf("[reach warning] crontab persistence unavailable: %v\n", err)
	}
	fmt.Printf("[reach warning] no reboot-safe user persistence available; starting a detached agent for this login only.\n")
	if err := startDetached(opt.AgentPath, cfgPath, filepath.Join(opt.DataDir, "agent.log"), filepath.Join(opt.DataDir, "reach-agent.pid")); err != nil {
		return "", err
	}
	return "detached process for this login only", nil
}

const launchdLabel = "dev.arthurlin.reach-agent"

func persistenceBackendName(mode string) string {
	if runtime.GOOS == "darwin" {
		if mode == "system" {
			return "launchd-daemon"
		}
		return "launchd-agent"
	}
	return "reach-agent-" + mode
}

func persistenceServiceName(mode string) string {
	if runtime.GOOS == "darwin" {
		return launchdLabel
	}
	return "reach-agent.service"
}

func startDarwinSystemSSHD(ctx context.Context) error {
	if err := probeSSH(ctx, "127.0.0.1", 22, 3*time.Second); err == nil {
		return nil
	}
	// Restart Remote Login only if the administrator left it enabled; never
	// turn it on (systemsetup -setremotelogin / launchctl enable): that is
	// the host-wide sshd policy (sshd_policy.go, round 3 P1-D).
	if _, err := exec.LookPath("launchctl"); err != nil {
		return errors.New("launchctl not found; cannot check macOS Remote Login")
	}
	out, _ := exec.CommandContext(ctx, "launchctl", "print-disabled", "system").CombinedOutput()
	st := sshdServiceState{Manager: "launchd", Name: "com.openssh.sshd", BootEnabled: darwinRemoteLoginEnabled(string(out))}
	if action, why := decideSSHDAction(st, false); action == sshdLeaveAlone {
		return fmt.Errorf("%w: %s (macOS Remote Login is off)", errSSHDNotPermitted, why)
	}
	if out, err := exec.CommandContext(ctx, "launchctl", "kickstart", "-k", "system/com.openssh.sshd").CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl kickstart sshd: %s", strings.TrimSpace(string(out)))
	}
	if err := probeSSH(ctx, "127.0.0.1", 22, 5*time.Second); err != nil {
		return fmt.Errorf("macOS sshd did not answer on 127.0.0.1:22 after kickstart: %w", err)
	}
	return nil
}

// darwinRemoteLoginEnabled parses `launchctl print-disabled system`: the
// sshd job is enabled when listed as "=> enabled" / "=> false" (older
// macOS). Missing or anything else counts as disabled (fail closed).
func darwinRemoteLoginEnabled(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, `"com.openssh.sshd"`) {
			continue
		}
		v := strings.TrimSpace(line[strings.Index(line, "=>")+2:])
		return v == "enabled" || v == "false"
	}
	return false
}

// chownPathToUser is only used for directories Reach itself owns; target
// account files go through writeAuthorizedKeysFile.
func chownPathToUser(path, username string) {
	uid, gid := lookupUIDGID(username)
	if uid != "" && gid != "" {
		_ = exec.Command("chown", "-R", uid+":"+gid, path).Run()
		return
	}
	_ = exec.Command("chown", "-R", username+":"+username, path).Run()
}

func lookupUIDGID(username string) (string, string) {
	if u, err := osuser.Lookup(username); err == nil && u.Uid != "" && u.Gid != "" {
		return u.Uid, u.Gid
	}
	uidOut, uidErr := exec.Command("id", "-u", username).Output()
	gidOut, gidErr := exec.Command("id", "-g", username).Output()
	if uidErr == nil && gidErr == nil {
		return strings.TrimSpace(string(uidOut)), strings.TrimSpace(string(gidOut))
	}
	return "", ""
}

func installLaunchAgent(ctx context.Context, agentPath, cfgPath, dataDir string) error {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return fmt.Errorf("could not determine home for LaunchAgent")
	}
	plistDir := filepath.Join(home, "Library", "LaunchAgents")
	plistPath := filepath.Join(plistDir, launchdLabel+".plist")
	if err := os.MkdirAll(plistDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(dataDir, "agent.log")
	if err := os.WriteFile(plistPath, []byte(launchdPlist(launchdLabel, agentPath, cfgPath, dataDir, logPath)), 0o644); err != nil {
		return err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	return bootstrapLaunchd(ctx, domain, launchdLabel, plistPath)
}

func installLaunchDaemon(ctx context.Context, agentPath, cfgPath, dataDir string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("LaunchDaemon install needs root")
	}
	plistDir := "/Library/LaunchDaemons"
	plistPath := filepath.Join(plistDir, launchdLabel+".plist")
	if err := os.MkdirAll(plistDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(dataDir, "agent.log")
	if err := os.WriteFile(plistPath, []byte(launchdPlist(launchdLabel, agentPath, cfgPath, dataDir, logPath)), 0o644); err != nil {
		return err
	}
	return bootstrapLaunchd(ctx, "system", launchdLabel, plistPath)
}

func bootstrapLaunchd(ctx context.Context, domain, label, plistPath string) error {
	if _, err := exec.LookPath("launchctl"); err != nil {
		return err
	}
	service := domain + "/" + label
	_ = exec.CommandContext(ctx, "launchctl", "bootout", service).Run()
	_ = exec.CommandContext(ctx, "launchctl", "bootout", domain, plistPath).Run()
	if out, err := exec.CommandContext(ctx, "launchctl", "bootstrap", domain, plistPath).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap %s failed: %w: %s", domain, err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "launchctl", "enable", service).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl enable %s failed: %w: %s", service, err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "launchctl", "kickstart", "-k", service).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl kickstart %s failed: %w: %s", service, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func launchdPlist(label, agentPath, cfgPath, dataDir, logPath string) string {
	args := append([]string{agentPath}, agentCommandArgs(cfgPath)...)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	b.WriteString("  <key>Label</key>\n  <string>" + plistEscape(label) + "</string>\n")
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, arg := range args {
		b.WriteString("    <string>" + plistEscape(arg) + "</string>\n")
	}
	b.WriteString("  </array>\n")
	b.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	b.WriteString("  <key>KeepAlive</key>\n  <true/>\n")
	b.WriteString("  <key>WorkingDirectory</key>\n  <string>" + plistEscape(dataDir) + "</string>\n")
	b.WriteString("  <key>StandardOutPath</key>\n  <string>" + plistEscape(logPath) + "</string>\n")
	b.WriteString("  <key>StandardErrorPath</key>\n  <string>" + plistEscape(logPath) + "</string>\n")
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func plistEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;", "'", "&apos;")
	return r.Replace(s)
}

func stopLaunchd(ctx context.Context, opt installOptions) {
	if _, err := exec.LookPath("launchctl"); err != nil {
		return
	}
	label := launchdLabel
	if svc := readInstallEnv(filepath.Join(opt.ConfigDir, "install.env"))["SERVICE_NAME"]; svc != "" {
		label = svc
	}
	if opt.InstallMode == "system" {
		service := "system/" + label
		_ = exec.CommandContext(ctx, "launchctl", "bootout", service).Run()
		_ = exec.CommandContext(ctx, "launchctl", "disable", service).Run()
		_ = os.Remove(filepath.Join("/Library/LaunchDaemons", label+".plist"))
		return
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	service := domain + "/" + label
	_ = exec.CommandContext(ctx, "launchctl", "bootout", service).Run()
	_ = exec.CommandContext(ctx, "launchctl", "disable", service).Run()
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		_ = os.Remove(filepath.Join(home, "Library", "LaunchAgents", label+".plist"))
	}
}

func installSystemdService(ctx context.Context, agentPath, cfgPath string) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return fmt.Errorf("systemctl is required for reach-agent system service")
	}
	unit := `[Unit]
Description=Reach target agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=` + agentExecStart(agentPath, cfgPath) + `
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
`
	if err := os.WriteFile("/etc/systemd/system/reach-agent.service", []byte(unit), 0o644); err != nil {
		return err
	}
	_ = exec.CommandContext(ctx, "systemctl", "disable", "--now", "reach-tunnel.service").Run()
	if out, err := exec.CommandContext(ctx, "systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "enable", "--now", "reach-agent.service").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable --now reach-agent failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func installUserSystemd(ctx context.Context, agentPath, cfgPath string) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, "systemctl", "--user", "list-units").Run(); err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	unitDir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		return err
	}
	unit := `[Unit]
Description=Reach target agent
After=default.target

[Service]
Type=simple
ExecStart=` + agentExecStart(agentPath, cfgPath) + `
Restart=always
RestartSec=10

[Install]
WantedBy=default.target
`
	if err := os.WriteFile(filepath.Join(unitDir, "reach-agent.service"), []byte(unit), 0o644); err != nil {
		return err
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl --user daemon-reload failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "systemctl", "--user", "enable", "--now", "reach-agent.service").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl --user enable --now failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if _, err := exec.LookPath("loginctl"); err == nil {
		if out, err := exec.CommandContext(ctx, "loginctl", "enable-linger", currentUsername()).CombinedOutput(); err != nil {
			fmt.Printf("[reach warning] could not enable linger; user service may not start before login: %s\n", strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func installCron(ctx context.Context, agentPath, cfgPath, dataDir string) error {
	if _, err := exec.LookPath("crontab"); err != nil {
		return err
	}
	logPath := filepath.Join(dataDir, "agent.log")
	pidPath := filepath.Join(dataDir, "reach-agent.pid")
	line := fmt.Sprintf("@reboot sleep 20; %s >> %s 2>&1", agentShellCommand(agentPath, cfgPath), shellQuote(logPath))
	current := ""
	if out, err := exec.CommandContext(ctx, "crontab", "-l").Output(); err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			if strings.Contains(l, "reach-agent") {
				continue
			}
			if strings.TrimSpace(l) != "" {
				current += l + "\n"
			}
		}
	}
	cmd := exec.CommandContext(ctx, "crontab", "-")
	cmd.Stdin = strings.NewReader(current + line + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("crontab install failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return startDetached(agentPath, cfgPath, logPath, pidPath)
}

func startDetached(agentPath, cfgPath, logPath, pidPath string) error {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return err
	}
	if pidPath != "" {
		if pid, ok := readPID(pidPath); ok && processAlive(pid) {
			fmt.Printf("[reach] reach-agent already running pid=%d\n", pid)
			return nil
		}
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	devNull, err := os.OpenFile(os.DevNull, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()
	cmd := exec.Command(agentPath, agentCommandArgs(cfgPath)...)
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = detachedSysProcAttr()
	if err := cmd.Start(); err != nil {
		return err
	}
	if pidPath != "" {
		_ = os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", cmd.Process.Pid)), 0o600)
	}
	fmt.Printf("[reach] started detached reach-agent pid=%d log=%s\n", cmd.Process.Pid, logPath)
	return cmd.Process.Release()
}

func readPID(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid, err == nil && pid > 0
}

func processAlive(pid int) bool {
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		// FindProcess opens a handle on Windows, so success means the PID exists;
		// Signal(0) is not supported there.
		_ = p.Release()
		return true
	}
	return p.Signal(syscall.Signal(0)) == nil
}

func agentCommandArgs(cfgPath string) []string {
	if isDiscoverableAgentConfig(cfgPath) {
		return nil
	}
	return []string{"run", "--config", cfgPath}
}

func agentCommand(agentPath, cfgPath string) string {
	quotedAgent := commandPathQuote(agentPath)
	if isDiscoverableAgentConfig(cfgPath) {
		return quotedAgent
	}
	return quotedAgent + " run --config " + commandPathQuote(cfgPath)
}

func commandPathQuote(path string) string {
	if runtime.GOOS != "windows" {
		return path
	}
	return `"` + strings.ReplaceAll(path, `"`, `\"`) + `"`
}

func agentExecStart(agentPath, cfgPath string) string {
	return agentCommand(agentPath, cfgPath)
}

func agentShellCommand(agentPath, cfgPath string) string {
	if isDiscoverableAgentConfig(cfgPath) {
		return shellQuote(agentPath)
	}
	return shellQuote(agentPath) + " run --config " + shellQuote(cfgPath)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func firstField(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func writeReachInfo(opt installOptions, prov provisionResponse, cfgPath string, plan localSSHPlan, wsPath, persistenceBackend string) error {
	infoPath := filepath.Join(opt.DataDir, "REACH_INFO.txt")
	configInfoPath := filepath.Join(opt.ConfigDir, "REACH_INFO.txt")
	pidPath := filepath.Join(opt.DataDir, "reach-agent.pid")
	knownHostsPath := filepath.Join(opt.ConfigDir, "known_hosts")
	installEnvPath := filepath.Join(opt.ConfigDir, "install.env")
	marker := "reach:" + prov.Machine.ID

	var b strings.Builder
	fmt.Fprintf(&b, "Reach target agent\n")
	fmt.Fprintf(&b, "==================\n\n")
	fmt.Fprintf(&b, "What this is:\n")
	fmt.Fprintf(&b, "Reach is a self-hosted reverse SSH tunnel manager. This machine runs reach-agent,\n")
	fmt.Fprintf(&b, "which opens an outbound tunnel to a Reach hub so an approved operator can SSH back\n")
	fmt.Fprintf(&b, "to this machine through the hub.\n\n")
	fmt.Fprintf(&b, "Who set it up:\n")
	fmt.Fprintf(&b, "Installed by: %s\n", installActor())
	fmt.Fprintf(&b, "Installed at: %s\n\n", time.Now().Format(time.RFC3339))
	fmt.Fprintf(&b, "Source code:\n%s\n\n", publicRepoURL)
	fmt.Fprintf(&b, "Hub/API:\n")
	fmt.Fprintf(&b, "API URL: %s\n", opt.APIURL)
	fmt.Fprintf(&b, "Hub SSH host: %s\n", prov.Hub.PublicHost)
	fmt.Fprintf(&b, "Hub SSH port: %d\n\n", prov.Hub.SSHPort)
	fmt.Fprintf(&b, "Machine:\n")
	fmt.Fprintf(&b, "Machine ID: %s\n", prov.Machine.ID)
	fmt.Fprintf(&b, "SSH alias: %s\n", prov.Machine.Slug)
	fmt.Fprintf(&b, "Target SSH user: %s\n", opt.TargetUser)
	fmt.Fprintf(&b, "Install mode: %s\n", opt.InstallMode)
	fmt.Fprintf(&b, "Transport: %s\n", opt.Transport)
	fmt.Fprintf(&b, "Local SSH mode: %s\n", plan.Mode)
	fmt.Fprintf(&b, "Local SSH loopback port: %d\n", plan.LocalPort)
	fmt.Fprintf(&b, "Assigned hub tunnel port: %d\n\n", prov.Tunnel.RemotePort)
	fmt.Fprintf(&b, "Created/touched files and directories:\n")
	fmt.Fprintf(&b, "Agent binary: %s\n", opt.AgentPath)
	fmt.Fprintf(&b, "Config directory: %s\n", opt.ConfigDir)
	fmt.Fprintf(&b, "Data directory: %s\n", opt.DataDir)
	fmt.Fprintf(&b, "Agent config: %s\n", cfgPath)
	fmt.Fprintf(&b, "Install metadata: %s\n", installEnvPath)
	fmt.Fprintf(&b, "Transparency info: %s\n", infoPath)
	if configInfoPath != infoPath {
		fmt.Fprintf(&b, "Transparency info copy: %s\n", configInfoPath)
	}
	fmt.Fprintf(&b, "Pinned hub host keys: %s\n", knownHostsPath)
	fmt.Fprintf(&b, "Tunnel private key: %s\n", filepath.Join(opt.DataDir, "tunnel_key"))
	fmt.Fprintf(&b, "Tunnel public key: %s\n", filepath.Join(opt.DataDir, "tunnel_key.pub"))
	fmt.Fprintf(&b, "Agent log: %s\n", filepath.Join(opt.DataDir, "agent.log"))
	fmt.Fprintf(&b, "Tunnel log: %s\n", filepath.Join(opt.DataDir, "tunnel.log"))
	fmt.Fprintf(&b, "PID file/fallback PID: %s\n", pidPath)
	fmt.Fprintf(&b, "Authorized keys touched: %s\n", plan.AuthFile)
	fmt.Fprintf(&b, "Authorized keys marker: %s\n", marker)
	if plan.UserSSHD {
		fmt.Fprintf(&b, "User sshd config: %s\n", plan.SSHDConfig)
		fmt.Fprintf(&b, "User sshd log: %s\n", plan.SSHDLog)
	}
	if plan.InternalSSHD {
		fmt.Fprintf(&b, "Internal SSH server host key: %s\n", plan.HostKeyPath)
		fmt.Fprintf(&b, "Internal SSH server log: %s\n", plan.SSHDLog)
	}
	if wsPath != "" && wsPath != opt.AgentPath {
		fmt.Fprintf(&b, "WebSocket carrier binary: %s\n", wsPath)
	}
	fmt.Fprintf(&b, "\nPersistence:\n")
	fmt.Fprintf(&b, "Active persistence backend: %s\n", persistenceBackend)
	fmt.Fprintf(&b, "Service name: reach-agent.service\n")
	if opt.InstallMode == "system" {
		fmt.Fprintf(&b, "Systemd service path: /etc/systemd/system/reach-agent.service\n")
		fmt.Fprintf(&b, "Fallback persistence may use root crontab or a detached process.\n")
	} else {
		home, _ := os.UserHomeDir()
		fmt.Fprintf(&b, "User systemd service path: %s\n", filepath.Join(home, ".config", "systemd", "user", "reach-agent.service"))
		fmt.Fprintf(&b, "Fallback persistence may use user crontab or a detached process.\n")
	}
	fmt.Fprintf(&b, "Older reach-tunnel.service units are disabled/removed during install/uninstall.\n\n")
	fmt.Fprintf(&b, "Uninstall:\n")
	if opt.InstallMode == "system" {
		fmt.Fprintf(&b, "sudo %s uninstall --mode system\n", opt.AgentPath)
	} else {
		fmt.Fprintf(&b, "%s uninstall --mode user\n", opt.AgentPath)
	}
	fmt.Fprintf(&b, "\nUninstall stops Reach services/processes, removes Reach-managed authorized_keys\n")
	fmt.Fprintf(&b, "lines marked with %s, removes local Reach config/data directories, removes the\n", marker)
	fmt.Fprintf(&b, "agent binary, and notifies the hub when possible.\n")

	content := []byte(b.String())
	var errs []error
	for _, path := range []string{infoPath, configInfoPath} {
		if err := os.WriteFile(path, content, 0o644); err != nil {
			errs = append(errs, fmt.Errorf("write %s: %w", path, err))
		}
	}
	return errors.Join(errs...)
}

func installActor() string {
	if sudoUser := os.Getenv("SUDO_USER"); sudoUser != "" && sudoUser != "root" {
		return sudoUser + " via sudo"
	}
	if u := currentUsername(); u != "" {
		return u
	}
	return "unknown"
}

func writeInstallEnv(opt installOptions, prov provisionResponse, cfgPath string, plan localSSHPlan) {
	content := fmt.Sprintf("MACHINE_ID='%s'\nSLUG='%s'\nREMOTE_PORT='%d'\nTUNNEL_USER='%s'\nTRANSPORT='%s'\nINSTALL_MODE='%s'\nSERVICE_NAME='%s'\nCONFIG_DIR='%s'\nDATA_DIR='%s'\nAGENT_CONFIG='%s'\nAGENT_PATH='%s'\nPID_FILE='%s'\nTARGET_AUTH_FILE='%s'\nLOCAL_SSH_MODE='%s'\nLOCAL_FORWARD_PORT='%d'\nTARGET_USER_NAME='%s'\n", prov.Machine.ID, prov.Machine.Slug, prov.Tunnel.RemotePort, prov.Tunnel.UnixUser, opt.Transport, opt.InstallMode, persistenceServiceName(opt.InstallMode), opt.ConfigDir, opt.DataDir, cfgPath, opt.AgentPath, filepath.Join(opt.DataDir, "reach-agent.pid"), plan.AuthFile, plan.Mode, plan.LocalPort, shellSafeEnvValue(opt.TargetUser))
	_ = os.WriteFile(filepath.Join(opt.ConfigDir, "install.env"), []byte(content), 0o600)
}

func uninstallCommand(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	mode := fs.String("mode", "auto", "install mode: auto, system, or user")
	configDir := fs.String("config-dir", "", "config directory")
	dataDir := fs.String("data-dir", "", "data directory")
	agentPath := fs.String("agent-path", "", "agent binary path")
	yes := fs.Bool("yes", false, "do not prompt")
	fs.BoolVar(yes, "y", false, "do not prompt")
	if err := fs.Parse(args); err != nil {
		return err
	}
	opt := installOptions{InstallMode: *mode, ConfigDir: *configDir, DataDir: *dataDir, AgentPath: *agentPath}
	if opt.InstallMode == "auto" {
		opt.InstallMode = defaultInstallMode()
	}
	applyModeDefaults(&opt)
	env := readInstallEnv(filepath.Join(opt.ConfigDir, "install.env"))
	for k, v := range env {
		switch k {
		case "CONFIG_DIR":
			opt.ConfigDir = v
		case "DATA_DIR":
			opt.DataDir = v
		case "AGENT_PATH":
			opt.AgentPath = v
		}
	}
	if opt.InstallMode == "system" && !canManageSystemInstall() {
		if runtime.GOOS == "windows" {
			return fmt.Errorf("Windows system uninstall needs an elevated Administrator PowerShell")
		}
		return fmt.Errorf("system uninstall needs root")
	}
	if !*yes {
		ans, err := promptDefault("Remove local Reach files and services?", "N", false)
		if err != nil {
			return err
		}
		if !strings.EqualFold(ans, "y") && !strings.EqualFold(ans, "yes") {
			return fmt.Errorf("cancelled")
		}
	}
	fmt.Printf("[reach] uninstalling Reach %s install\n", opt.InstallMode)
	sendUninstallIntent(ctx, opt, env, "user_uninstall", false)
	stopPersistence(ctx, opt)
	removeAuthorizedKeyMarker(env)
	removePID(env["PID_FILE"])
	sendUninstallIntent(ctx, opt, env, "user_uninstall_complete", true)
	if opt.DataDir != "" {
		_ = os.RemoveAll(opt.DataDir)
	}
	if opt.ConfigDir != "" {
		_ = os.RemoveAll(opt.ConfigDir)
	}
	if opt.AgentPath != "" && isReachAgentBinaryName(filepath.Base(opt.AgentPath)) {
		_ = os.Remove(opt.AgentPath)
	}
	fmt.Println("[reach] uninstall complete")
	return nil
}

func isReachAgentBinaryName(name string) bool {
	return name == "reach-agent" || strings.EqualFold(name, "reach-agent.exe")
}

func sendUninstallIntent(ctx context.Context, opt installOptions, env map[string]string, reason string, complete bool) {
	machineID := env["MACHINE_ID"]
	if machineID == "" {
		return
	}
	cfgPath := env["AGENT_CONFIG"]
	if cfgPath == "" {
		cfgPath = filepath.Join(opt.ConfigDir, "agent.yaml")
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil || cfg.Heartbeat.APIURL == "" || cfg.Heartbeat.Token == "" {
		return
	}
	path := "/api/client/agent/uninstall-intent"
	if complete {
		path = "/api/client/agent/uninstall-complete"
	}
	payload := map[string]string{"machine_id": machineID, "reason": reason}
	_ = postJSON(ctx, strings.TrimRight(cfg.Heartbeat.APIURL, "/")+path, payload, nil, cfg.Heartbeat.Token)
}

func shellSafeEnvValue(s string) string {
	return strings.NewReplacer("'", "", "\n", "", "\r", "").Replace(s)
}

func readInstallEnv(path string) map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[k] = strings.Trim(strings.TrimSpace(v), "'")
	}
	return out
}

func stopPersistence(ctx context.Context, opt installOptions) {
	if runtime.GOOS == "windows" {
		stopWindowsPersistence(ctx, opt)
		return
	}
	if runtime.GOOS == "darwin" {
		stopLaunchd(ctx, opt)
		removeReachCrontab(ctx)
		_ = exec.CommandContext(ctx, "pkill", "-f", "reach-agent run --config").Run()
		_ = exec.CommandContext(ctx, "pkill", "-f", "user-sshd/sshd_config").Run()
		return
	}
	if opt.InstallMode == "system" {
		_ = exec.CommandContext(ctx, "systemctl", "disable", "--now", "reach-agent.service").Run()
		_ = exec.CommandContext(ctx, "systemctl", "disable", "--now", "reach-tunnel.service").Run()
		_ = os.Remove("/etc/systemd/system/reach-agent.service")
		_ = os.Remove("/etc/systemd/system/reach-tunnel.service")
		_ = exec.CommandContext(ctx, "systemctl", "daemon-reload").Run()
	} else {
		_ = exec.CommandContext(ctx, "systemctl", "--user", "disable", "--now", "reach-agent.service").Run()
		home, _ := os.UserHomeDir()
		_ = os.Remove(filepath.Join(home, ".config", "systemd", "user", "reach-agent.service"))
		_ = exec.CommandContext(ctx, "systemctl", "--user", "daemon-reload").Run()
		removeReachCrontab(ctx)
	}
	_ = exec.CommandContext(ctx, "pkill", "-f", "reach-agent run --config").Run()
	_ = exec.CommandContext(ctx, "pkill", "-f", "user-sshd/sshd_config").Run()
}

func removeReachCrontab(ctx context.Context) {
	if _, err := exec.LookPath("crontab"); err != nil {
		return
	}
	out, err := exec.CommandContext(ctx, "crontab", "-l").Output()
	if err != nil {
		return
	}
	var kept []string
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line, "reach-agent") {
			continue
		}
		if strings.TrimSpace(line) != "" {
			kept = append(kept, line)
		}
	}
	cmd := exec.CommandContext(ctx, "crontab", "-")
	cmd.Stdin = strings.NewReader(strings.Join(kept, "\n") + "\n")
	_ = cmd.Run()
}

func removeAuthorizedKeyMarker(env map[string]string) {
	machineID := env["MACHINE_ID"]
	authFile := env["TARGET_AUTH_FILE"]
	if machineID == "" || authFile == "" {
		return
	}
	b, err := readAuthorizedKeysFile(authFile)
	if err != nil || b == nil {
		return
	}
	marker := " reach:" + machineID
	var kept []string
	for _, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, marker) {
			continue
		}
		if line != "" {
			kept = append(kept, line)
		}
	}
	_ = writeAuthorizedKeysFile(authFile, authKeysAccountFromEnv(env), []byte(strings.Join(kept, "\n")+"\n"))
}

// authKeysAccountFromEnv describes the account whose authorized_keys an
// uninstall rewrites (see Daemon.authKeysAccount).
func authKeysAccountFromEnv(env map[string]string) keyFileAccount {
	system := env["INSTALL_MODE"] == "system"
	chown := system && os.Geteuid() == 0 && env["LOCAL_SSH_MODE"] != "user-sshd" && env["LOCAL_SSH_MODE"] != "internal-sshd"
	acct := keyFileAccount{User: env["TARGET_USER_NAME"], Chown: chown, Strict: system}
	if env["LOCAL_SSH_MODE"] == "internal-sshd" && system && os.Geteuid() == 0 && runtime.GOOS != "windows" && !isRootAccount(env["TARGET_USER_NAME"]) {
		acct.GroupReader = env["TARGET_USER_NAME"]
	}
	return acct
}

func removePID(path string) {
	if path == "" {
		return
	}
	if pid, ok := readPID(path); ok && processAlive(pid) {
		if p, err := os.FindProcess(pid); err == nil {
			if runtime.GOOS == "windows" {
				// taskkill /T also stops the agent's internal-sshd child.
				_ = exec.Command("taskkill.exe", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
				_ = p.Kill()
			} else {
				_ = p.Signal(syscall.SIGTERM)
			}
		}
	}
	_ = os.Remove(path)
}

func distroString() string {
	if runtime.GOOS == "windows" {
		return windowsDistroString()
	}
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return runtime.GOOS
	}
	vals := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			vals[k] = strings.Trim(v, "\"")
		}
	}
	return strings.TrimSpace(vals["ID"] + " " + vals["VERSION_ID"])
}

var nonSlugRE = regexp.MustCompile(`[^a-z0-9]+`)

func normalizeSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonSlugRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 32 {
		s = strings.Trim(s[:32], "-")
	}
	if len(s) < 3 {
		s = "box-" + s
	}
	if len(s) < 3 {
		s = "box-" + runtime.GOOS
	}
	return s
}

func atoi(s string) int {
	v, _ := strconv.Atoi(s)
	return v
}
