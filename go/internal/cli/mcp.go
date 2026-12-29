// Port of mj-cli/src/mcp.rs.
//
// `mj mcp`: manage the stdio MCP servers every new session receives.

package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// mcpArgs are the arguments of `mj mcp`.
type mcpArgs struct {
	command mcpCommand
}

// mcpCommand is a `mj mcp` subcommand.
//
//sumtype:decl
type mcpCommand interface{ isMcpCommand() }

// mcpCommandAdd adds a stdio MCP server to every new session.
type mcpCommandAdd struct {
	// name is what the harness namespaces this server's tools under.
	name string
	// env are literal environment entries, as KEY=VALUE. Repeatable.
	env []string
	// envFromEnv pass an inherited variable through, as KEY or KEY=SOURCE.
	// Repeatable.
	envFromEnv []string
	// envFromSecret read a variable from secrets.toml, as KEY or
	// KEY=SECRET. Repeatable.
	envFromSecret []string
	// command is the executable and its arguments, after `--`. Required.
	command []string
}

// mcpCommandList lists the configured MCP servers.
type mcpCommandList struct {
	// json prints a JSON array instead of one line per server.
	json bool
}

// mcpCommandRemove removes a configured MCP server by name.
type mcpCommandRemove struct {
	// name is the server name to remove.
	name string
}

func (mcpCommandAdd) isMcpCommand()    {}
func (mcpCommandList) isMcpCommand()   {}
func (mcpCommandRemove) isMcpCommand() {}

// bind declares the mcp subcommands on cmd; run runs the parsed command.
//
// The command of `mcp add` is `#[arg(trailing_var_arg = true,
// allow_hyphen_values = true)]`: options may come before and between the
// name and the command, but from the command's first word on every word,
// `--env` and `-y` included, belongs to the command.
func (args *mcpArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)

	var add mcpCommandAdd
	addCmd := subcommand("add", "Add a stdio MCP server to every new session")
	meta.subcommand(addCmd)
	addClap := clapOf(addCmd)
	addClap.positional("name", "Name the harness namespaces this server's tools under", storeString(&add.name), required())
	addClap.option("env", "Literal environment entry, as KEY=VALUE. Repeatable", appendString(&add.env), multiple(), withValueName("KEY=VALUE"))
	addClap.option("env_from_env", "Pass an inherited variable through, as KEY or KEY=SOURCE. Repeatable", appendString(&add.envFromEnv), multiple(), withValueName("KEY[=SOURCE]"))
	addClap.option("env_from_secret", "Read a variable from secrets.toml, as KEY or KEY=SECRET. Repeatable", appendString(&add.envFromSecret), multiple(), withValueName("KEY[=SECRET]"))
	addClap.positional("command", "Executable and arguments, after `--`", appendString(&add.command), multiple(), required(), trailingHyphenValues())
	leaf(addCmd, func() error {
		args.command = add
		return run()
	})

	var list mcpCommandList
	listCmd := subcommand("list", "List the configured MCP servers")
	meta.subcommand(listCmd)
	clapOf(listCmd).flag(&list.json, "json", "Print a JSON array instead of one line per server")
	leaf(listCmd, func() error {
		args.command = list
		return run()
	})

	var remove mcpCommandRemove
	removeCmd := subcommand("remove", "Remove a configured MCP server by name")
	meta.subcommand(removeCmd)
	clapOf(removeCmd).positional("name", "Server name to remove", storeString(&remove.name), required())
	leaf(removeCmd, func() error {
		args.command = remove
		return run()
	})
	group(cmd, true, nil)
}

// mcpRun runs `mj mcp`.
func mcpRun(args mcpArgs) error {
	switch command := args.command.(type) {
	case mcpCommandAdd:
		return mcpAdd(command)
	case mcpCommandList:
		return mcpList(command)
	case mcpCommandRemove:
		return mcpRemove(command)
	}
	panic(fmt.Sprintf("mcpRun: unknown subcommand %T", args.command))
}

func mcpAdd(args mcpCommandAdd) error {
	command := slices.Clone(args.command)
	if len(command) > 0 && command[0] == "--" {
		command = command[1:]
	}
	if len(command) == 0 {
		return l10n.Errorf("an MCP server needs a command after `--`")
	}
	program, arguments := command[0], command[1:]
	sources := map[string]core.EnvironmentValue{}
	for _, entry := range args.env {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			return l10n.Errorf("--env %s must be KEY=VALUE", core.RustDebugString(entry))
		}
		if err := mcpInsertEnv(sources, key, core.EnvironmentValueLiteral{Value: value}); err != nil {
			return err
		}
	}
	for _, entry := range args.envFromEnv {
		key, source, ok := strings.Cut(entry, "=")
		if !ok {
			source = entry
		}
		if err := mcpInsertEnv(sources, key, core.EnvironmentValueFromEnv{Value: source}); err != nil {
			return err
		}
	}
	for _, entry := range args.envFromSecret {
		key, secret, ok := strings.Cut(entry, "=")
		if !ok {
			secret = entry
		}
		if err := mcpInsertEnv(sources, key, core.EnvironmentValueFromSecret{Value: secret}); err != nil {
			return err
		}
	}
	server := core.McpServerConfig{
		Command: program,
		Args:    slices.Clone(arguments),
		Env:     core.EnvironmentFromSources(sources),
	}
	name := args.name
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		if _, exists := config.Mcp.Servers[name]; exists {
			return struct{}{}, l10n.Errorf("an MCP server named %s is already configured; remove it first with `%s`",
				core.RustDebugString(name), core.MjCommand("mcp remove "+name))
		}
		if config.Mcp.Servers == nil {
			config.Mcp.Servers = map[string]core.McpServerConfig{}
		}
		config.Mcp.Servers[name] = server
		return struct{}{}, nil
	}); err != nil {
		return err
	}
	printReportLine(l10n.F("added MCP server %s", name))
	fmt.Println(l10n.F("New sessions receive it; apply it to a running session with `%s` or to a stopped one with `%s`.", core.MjCommand("restart --session <session>"), core.MjCommand("resume --session <session>")))
	return nil
}

func mcpInsertEnv(sources map[string]core.EnvironmentValue, key string, value core.EnvironmentValue) error {
	if key == "" {
		return l10n.Errorf("an MCP server environment entry needs a name")
	}
	if _, exists := sources[key]; exists {
		return l10n.Errorf("environment variable %s is given more than once", core.RustDebugString(key))
	}
	sources[key] = value
	return nil
}

func mcpList(args mcpCommandList) error {
	if args.json {
		speakEnglish()
	}
	config, err := core.ConfigLoad()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(config.Mcp.Servers))
	for name := range config.Mcp.Servers {
		names = append(names, name)
	}
	slices.Sort(names)
	if args.json {
		type listed struct {
			Name    string   `json:"name"`
			Command string   `json:"command"`
			Args    []string `json:"args"`
			Env     []string `json:"env"`
		}
		servers := make([]listed, 0, len(names))
		for _, name := range names {
			server := config.Mcp.Servers[name]
			env := []string{}
			for key := range server.Env.Sources() {
				env = append(env, key)
			}
			slices.Sort(env)
			servers = append(servers, listed{Name: name, Command: server.Command, Args: append([]string{}, server.Args...), Env: env})
		}
		encoded, err := core.SerdeJSON(servers)
		if err != nil {
			return err
		}
		fmt.Println(string(encoded))
		return nil
	}
	if len(names) == 0 {
		fmt.Println(l10n.T("no configured MCP servers"))
		return nil
	}
	for _, name := range names {
		server := config.Mcp.Servers[name]
		var line strings.Builder
		line.WriteString(name)
		line.WriteByte('\t')
		line.WriteString(server.Command)
		for _, argument := range server.Args {
			line.WriteByte(' ')
			line.WriteString(argument)
		}
		if !server.Env.IsEmpty() {
			keys := make([]string, 0, len(server.Env.Sources()))
			for key := range server.Env.Sources() {
				keys = append(keys, key)
			}
			slices.Sort(keys)
			line.WriteString("\tenv ")
			line.WriteString(strings.Join(keys, ","))
		}
		printReportLine(line.String())
	}
	return nil
}

func mcpRemove(args mcpCommandRemove) error {
	name := args.name
	if _, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		if _, exists := config.Mcp.Servers[name]; !exists {
			configured := make([]string, 0, len(config.Mcp.Servers))
			for configuredName := range config.Mcp.Servers {
				configured = append(configured, configuredName)
			}
			slices.Sort(configured)
			if len(configured) == 0 {
				return struct{}{}, l10n.Errorf("no MCP server named %s is configured; none are configured", core.RustDebugString(name))
			}
			return struct{}{}, l10n.Errorf("no MCP server named %s is configured; configured: %s",
				core.RustDebugString(name), strings.Join(configured, ", "))
		}
		delete(config.Mcp.Servers, name)
		return struct{}{}, nil
	}); err != nil {
		return err
	}
	printReportLine(l10n.F("removed MCP server %s", name))
	fmt.Println(l10n.F("Apply the change to a running session with `%s` or to a stopped one with `%s`.", core.MjCommand("restart --session <session>"), core.MjCommand("resume --session <session>")))
	return nil
}
