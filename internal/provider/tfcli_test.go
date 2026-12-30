package provider

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/go-plugin"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6/tf6server"

	"github.com/Devaansh/terraform-provider-lucidity/internal/client"
)

// tfCLI runs terraform commands against the provider under test and returns
// what the user would read. terraform-plugin-testing (harness_test.go) can't
// check warnings; this can.
type tfCLI struct {
	t   *testing.T
	bin string
	dir string
	env []string
	mu  sync.Locker // the mock's lock, see run
}

func newTFCLI(t *testing.T, c *client.Client, mu sync.Locker) *tfCLI {
	t.Helper()
	bin, err := exec.LookPath("terraform")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("terraform is not on the PATH")
		}
		t.Skip("terraform is not on the PATH")
	}
	ctx, cancel := context.WithCancel(context.Background())
	started, closed := make(chan *plugin.ReattachConfig), make(chan struct{})
	served := make(chan error, 1)
	factory := providerserver.NewProtocol6(&LucidityProvider{version: "test", baseURLOverride: c.BaseURL()})
	go func() {
		served <- tf6server.Serve("registry.terraform.io/hashicorp/lucidity", func() tfprotov6.ProviderServer { return factory() },
			tf6server.WithDebug(ctx, started, closed), tf6server.WithoutLogStderrOverride())
	}()
	var rc *plugin.ReattachConfig
	select {
	case rc = <-started:
	case err := <-served:
		cancel()
		t.Fatalf("starting the provider: %v", err)
	}
	t.Cleanup(func() { cancel(); <-closed })

	reattach, err := json.Marshal(map[string]any{"registry.terraform.io/hashicorp/lucidity": map[string]any{
		"Protocol": string(rc.Protocol), "ProtocolVersion": rc.ProtocolVersion, "Pid": rc.Pid, "Test": rc.Test,
		"Addr": map[string]string{"Network": rc.Addr.Network(), "String": rc.Addr.String()},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cli := &tfCLI{t: t, bin: bin, dir: t.TempDir(), mu: mu}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "TF_") && !strings.HasPrefix(kv, "LUCIDITY_") {
			cli.env = append(cli.env, kv)
		}
	}
	cli.env = append(cli.env, "TF_REATTACH_PROVIDERS="+string(reattach), "TF_IN_AUTOMATION=1", "CHECKPOINT_DISABLE=1", "TF_CLI_CONFIG_FILE="+os.DevNull)
	return cli
}

func (c *tfCLI) config(body string) {
	c.t.Helper()
	if err := os.WriteFile(filepath.Join(c.dir, "main.tf"), []byte(mockProviderConfig+body), 0o600); err != nil {
		c.t.Fatal(err)
	}
}

var boxAndSpace = regexp.MustCompile(`[\s│╷╵]+`)

// run returns the output on one line: diagnostics are wrapped in a box, so
// any message could be split anywhere.
func (c *tfCLI) run(wantOK bool, args ...string) string {
	c.t.Helper()
	cmd := exec.Command(c.bin, append(args, "-no-color")...)
	cmd.Dir, cmd.Env = c.dir, c.env
	// Taking the lock on both sides orders this command's API calls against
	// the test's own use of the mock, so tests can read and change the mock
	// between commands without locking.
	c.syncMock()
	b, err := cmd.CombinedOutput()
	c.syncMock()
	if (err == nil) != wantOK {
		c.t.Fatalf("terraform %s: got error %v, want success = %v\n%s", strings.Join(args, " "), err, wantOK, b)
	}
	return boxAndSpace.ReplaceAllString(string(b), " ")
}

func (c *tfCLI) syncMock() {
	c.mu.Lock()
	defer c.mu.Unlock()
}

func (c *tfCLI) plan() string  { c.t.Helper(); return c.run(true, "plan") }
func (c *tfCLI) apply() string { c.t.Helper(); return c.run(true, "apply", "-auto-approve") }

func wantOutput(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(out, p) {
			t.Fatalf("output doesn't contain %q:\n%s", p, out)
		}
	}
}

func rejectOutput(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if strings.Contains(out, p) {
			t.Fatalf("output contains %q:\n%s", p, out)
		}
	}
}
