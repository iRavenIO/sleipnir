package app

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/iRavenIO/odin/pkg/clock"
	"github.com/iRavenIO/odin/pkg/install"
	"github.com/iRavenIO/odin/pkg/once"

	"github.com/iRavenIO/sleipnir/internal/api"
)

// The file and the routes that the service registers describe the same thing.
func TestOpenAPI_AgreesWithRoutes(t *testing.T) {
	doc, err := openapi3.NewLoader().LoadFromFile("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := doc.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	var described, served, ids []string
	for path, item := range doc.Paths.Map() {
		for method, operation := range item.Operations() {
			described = append(described, method+" "+path)
			if operation.OperationID == "" || slices.Contains(ids, operation.OperationID) {
				t.Errorf("%s %s needs an operationId of its own", method, path)
			}
			ids = append(ids, operation.OperationID)
		}
	}
	p := &program{boot: boot{baseURL: "https://sleipnir.test"}, install: install.NewReader(nil, clock.System{})}
	for _, r := range p.router(&api.Service{}).Routes() {
		served = append(served, r.Pattern)
	}
	slices.Sort(described)
	slices.Sort(served)
	if !slices.Equal(described, served) {
		t.Errorf("described: %v\nserved: %v", described, served)
	}
}

func TestMigrations_HoldTheTableOfTheKeys(t *testing.T) {
	want, err := once.Tables("sleipnir_")
	if err != nil {
		t.Fatal(err)
	}
	have, err := os.ReadFile("../../migrations/0001_runs.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(have), want) {
		t.Error("the table of odin/pkg/once has another form")
	}
}

func TestReadBoot_NamesWhatIsMissing(t *testing.T) {
	all := map[string]string{"ODIN_NAME": "north", "ODIN_BASE_URL": "https://a.test", "ODIN_TENANT_ID": "tnt_1",
		"ODIN_SLEIPNIR_DB_URL": "http://db", "ODIN_CACHE_URL": "redis://c", "ODIN_QUEUE_URL": "nats://q",
		"ODIN_KEYSERVICE_URL": "http://k", "ODIN_KEYSERVICE_ROLE": "sleipnir-api"}
	get := func(name string) string { return all[name] }
	if _, err := readBoot(get); err != nil {
		t.Fatal(err)
	}
	delete(all, "ODIN_SLEIPNIR_DB_URL")
	if _, err := readBoot(get); err == nil || !strings.Contains(err.Error(), "ODIN_SLEIPNIR_DB_URL") {
		t.Errorf("got %v", err)
	}
}
