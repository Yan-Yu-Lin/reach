package main

import (
	"os"
	"strings"
	"testing"
)

func testManifest() releaseManifest {
	m := releaseManifest{Schema: 1, Project: "reach-agent", Version: "0.3.0-dev.20261128T000000Z.gabc", Assets: map[string]releaseAsset{}}
	for _, t := range releaseTargets {
		m.Assets[t.Name] = releaseAsset{SHA256: strings.Repeat("ab", 32), Size: 1}
	}
	return m
}

func readTemplates(t *testing.T) ([]byte, []byte) {
	t.Helper()
	sh, err := os.ReadFile("../../setup.sh")
	if err != nil {
		t.Fatal(err)
	}
	ps, err := os.ReadFile("../../setup.ps1")
	if err != nil {
		t.Fatal(err)
	}
	return sh, ps
}

// The Mac and the hub must render byte-identical scripts (daybreak P2-F).
func TestRenderSetupIsDeterministicAndComplete(t *testing.T) {
	sh, ps := readTemplates(t)
	a1, b1, err := renderSetupScripts(testManifest(), "https://tunnels.example.com/", sh, ps)
	if err != nil {
		t.Fatal(err)
	}
	a2, b2, _ := renderSetupScripts(testManifest(), "https://tunnels.example.com", sh, ps)
	if string(a1) != string(a2) || string(b1) != string(b2) {
		t.Fatal("rendering is not deterministic")
	}
	out := string(a1)
	for _, want := range []string{
		`API_URL="${REACH_API_URL:-https://tunnels.example.com}"`,
		`REACH_PINNED_VERSION="0.3.0-dev.20261128T000000Z.gabc"`,
		`REACH_PINNED_SHA256S="reach-agent_linux_amd64=`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("setup.sh lacks %q", want)
		}
	}
	if strings.Contains(out, "your-domain.example") || strings.Contains(string(b1), "your-domain.example") {
		t.Fatal("placeholder left in rendered scripts")
	}
	// setup.ps1 trusts only these pins (PowerShell 5.1 has no Ed25519).
	for _, want := range []string{"reach-agent_windows_amd64.exe=", "reach-agent_windows_arm64.exe="} {
		if !strings.Contains(string(b1), want) {
			t.Fatalf("setup.ps1 lacks the %s pin", want)
		}
	}
}

func TestRenderSetupRejectsUnsafeInput(t *testing.T) {
	sh, ps := readTemplates(t)
	for _, url := range []string{"http://tunnels.example.com", "https://tunnels.your-domain.example", "https://a.example/|x", "https://a.example\"; id"} {
		if _, _, err := renderSetupScripts(testManifest(), url, sh, ps); err == nil {
			t.Fatalf("accepted API URL %q", url)
		}
	}
	m := testManifest()
	m.Version = "1.0\"$(id)"
	if _, _, err := renderSetupScripts(m, "https://tunnels.example.com", sh, ps); err == nil {
		t.Fatal("accepted unsafe version")
	}
}
