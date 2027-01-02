//go:build contract

package main

import (
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// drivers is the commit whose contract the command has to keep.
const drivers = "1a501d11ca54b6e90f198b5707fa15c1e60f7477"

// The command stands in a flow of Skein for an agent, through the driver that starts a program. It needs uv and the network.
func TestTheContractOfSkein(t *testing.T) {
	bad := calls("hand_in", `{"sum":"three"}`)
	p := newPlace(t, calls("hand_in", `{"sum":3}`), says("It is 3."), calls("cannot", `{"reason":"There is no number.","missing":[]}`), bad, bad, bad)
	bin := filepath.Join(t.TempDir(), "sleipnir")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	args := slices.Concat([]string{"run", "--no-project", "--no-sources", "--python", "3.13", "--with", "skein-core==0.11.3", "--with",
		"skein-drivers-agent @ git+https://github.com/iRavenIO/skein-drivers@" + drivers + "#subdirectory=packages/agent",
		"python", "../../test/contract/check.py", t.TempDir(), bin}, p.args("--input", "agent"))
	out, err := exec.CommandContext(t.Context(), "uv", args...).CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
}
