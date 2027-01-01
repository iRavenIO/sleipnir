// Package sleipnir holds what the service declares at the root of the module: its settings and its migrations.
package sleipnir

import (
	"embed"

	"github.com/iRavenIO/odin/pkg/settings"
)

// Migrations is here because an embedded folder must lie below the file that embeds it.
//
//go:embed migrations/*.sql
var Migrations embed.FS

// The settings of the service.
const (
	SettingModel      = "sleipnir.model.name"
	SettingDoor       = "sleipnir.model.door"
	SettingKey        = "sleipnir.runs.key"
	SettingWindow     = "sleipnir.model.window"
	SettingServers    = "sleipnir.tools.servers"
	SettingTurns      = "sleipnir.limits.turns"
	SettingMinutes    = "sleipnir.limits.minutes"
	SettingModelCalls = "sleipnir.limits.model_calls"
	SettingMaxRuns    = "sleipnir.work.max_runs"
	SettingOrigins    = "sleipnir.origin.clients"
	SettingPolicy     = "sleipnir.policy.default"
)

// Settings declares the settings of the service.
func Settings() *settings.Set {
	number := func(name string, def int, low, high float64) settings.Def {
		return settings.Def{Name: name, Type: "number", Default: def, Min: &low, Max: &high, WriteRole: "admin"}
	}
	return settings.Declare("sleipnir", []settings.Def{
		// Without a model the service makes no run.
		{Name: SettingModel, Type: "text", Default: "", WriteRole: "admin"},
		{Name: SettingDoor, Type: "text", Default: "anthropic_messages", WriteRole: "admin",
			Allowed: []string{"anthropic_messages", "openai_responses", "openai_chat"}},
		// The key of the service at Heimdall, with which it gets a credential for each run.
		{Name: SettingKey, Type: "secret", WriteRole: "admin"},
		// How many tokens the model can hold. With 0 a run is never made shorter.
		number(SettingWindow, 0, 0, 10_000_000),
		// The MCP servers that a run may name: the name of each, with its address.
		{Name: SettingServers, Type: "map", Default: map[string]string{}, WriteRole: "admin"},
		// The programs that may name the origin of a run: the id of the client of each key, with a short name for the program.
		{Name: SettingOrigins, Type: "map", Default: map[string]string{}, WriteRole: "admin"},
		// The policy of every run of a client, as JSON. Without one no client can start a run.
		{Name: SettingPolicy, Type: "text", Default: "", WriteRole: "admin"},
		// The most that a run can have. A create can ask for less.
		number(SettingTurns, 50, 1, 50),
		number(SettingMinutes, 30, 1, 30),
		number(SettingModelCalls, 300, 1, 300),
		// How many runs one copy of the worker holds.
		number(SettingMaxRuns, 200, 1, 10_000),
	}).Needs("object_store")
}
