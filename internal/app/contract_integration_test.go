//go:build integration

package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/iRavenIO/odin/pkg/ids"

	"github.com/iRavenIO/sleipnir/door/standin"
)

// The commits whose contract the service has to keep.
const (
	skeinDrivers = "1a501d11ca54b6e90f198b5707fa15c1e60f7477"
	skeinOdin    = "a428e997c68d5fe01e3ed47f879be39280b454f8"
)

// A flow of Skein hands a step to the service, through the driver for it. It needs uv and the network.
func TestTheContractOfSkein(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv is not there")
	}
	w := newWorld(t)
	w.migrate(t)
	hands := func(tool, args string) standin.Step {
		step := answer("tool_calls", fmt.Sprintf(`{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]}`,
			ids.New("call"), tool, args))
		step.Ceiling = 25
		return step
	}
	bad := func() standin.Step { return hands("hand_in", `{"sum":"three"}`) }
	s := w.scene(t, hands("hand_in", `{"sum":3}`), hands("cannot", `{"reason":"There is no number.","missing":[]}`), bad(), bad(), bad())
	env := append(slices.Clone(w.env), "ODIN_TENANT_ID="+s.tenant, "ODIN_BASE_URL="+s.variable("ODIN_BASE_URL"))
	base := w.service(t, API, env)
	w.service(t, Work, append(env, "ODIN_KEYSERVICE_TOKEN_FILE="+w.tokenFile("work")))
	folder := t.TempDir()
	key := w.issuer.KeyWith(t, map[string]any{"client": ids.New("kcl"), "tid": s.tenant}, "sleipnir.run")
	must(t, os.WriteFile(filepath.Join(folder, "credential"), []byte(key), 0o600))
	from := func(name, repository, commit string) string {
		return "skein-drivers-" + name + " @ git+https://github.com/iRavenIO/" + repository + "@" + commit + "#subdirectory=packages/" + name
	}
	cmd := exec.CommandContext(t.Context(), "uv", "run", "--no-project", "--no-sources", "--python", "3.13", "--with", "skein-core==0.11.3",
		"--with", from("agent", "skein-drivers", skeinDrivers), "--with", from("odin", "skein-odin", skeinOdin),
		"python", "../../test/contract/service.py", folder, strings.TrimSuffix(base, "/sleipnir/v1"))
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}
