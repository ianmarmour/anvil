package shortcut

import (
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBuildValidXMLAndMetrics(t *testing.T) {
	data, err := Build(Config{
		ServerURL: "http://192.168.1.2/",
		User:      "IAN",
		Password:  `p&ss<word>"1`,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Verify well-formed XML via stdlib decoder.
	dec := xml.NewDecoder(bytes.NewReader(data))
	for {
		if _, err := dec.Token(); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("invalid XML plist: %v", err)
		}
	}

	text := string(data)
	for _, want := range []string{
		"<string>Anvil Health Sync</string>",
		"<string>http://192.168.1.2</string>",
		"<string>IAN</string>",
		"p&amp;ss&lt;word&gt;&#34;1",
		"<string>Weight</string>",
		"<string>Body Fat Percentage</string>",
		"<string>Lean Body Mass</string>",
		"<string>Body Mass Index</string>",
		"<string>Heart Rate</string>",
		"<string>count/min</string>",
		"<string>%</string>",
		"<string>count</string>",
		"<string>kg</string>",
		"/health-sync/next?since=2026-01-01",
		"/health-sync/ack?reading_id=",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("expected plist to contain %q", want)
		}
	}

	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("plutil"); err == nil {
			tmp := filepath.Join(t.TempDir(), "test.plist")
			if err := os.WriteFile(tmp, data, 0o600); err != nil {
				t.Fatalf("write temp plist: %v", err)
			}
			cmd := exec.Command("plutil", "-lint", tmp)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("plutil -lint failed: %v (%s)", err, string(out))
			}
		}
	}
}

func TestBuildZeroValueDefaults(t *testing.T) {
	data, err := Build(Config{})
	if err != nil {
		t.Fatalf("Build zero Config: %v", err)
	}
	text := string(data)
	if !strings.Contains(text, defaultServerURL) || !strings.Contains(text, defaultUser) {
		t.Fatalf("expected default URL and user in zero-value Config output")
	}
}
