// How mj reads its command line: the part of clap_builder 4.6 that the
// command line exercises, over the command tree and the argument
// declarations of clapstyle.go. Port of clap_builder's parser/parser.rs
// (the argument loop, `react`, the environment and default values),
// parser/validator.rs (conflicts and required arguments), output/usage.rs
// (the usage line of an error), error/format.rs (how an error prints) and
// parser/features/suggestions.rs (the "similar ... exists" tips).
//
// Rust's mj lets clap decide what a command line means, so every word is
// read in order as clap reads it: an option waiting for its value refuses a
// following option instead of taking it as the value, `--help` and
// `--version` answer where they stand, a subcommand's name ends its
// parent's arguments, and a trailing argument that takes hyphenated words
// takes everything after its first word.

package cli

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/spf13/cobra"
)

// clapAction is what an argument does when the command line gives it (clap's
// ArgAction, the variants mj declares).
type clapAction int

const (
	// clapSet stores one value; a second occurrence is refused.
	clapSet clapAction = iota
	// clapAppend stores every value given.
	clapAppend
	// clapSetTrue is a flag.
	clapSetTrue
	// clapHelp and clapVersion answer with the help or the version.
	clapHelp
	clapVersion
)

// valueSource is where an argument's value came from, ordered as clap
// orders ValueSource: a later one wins when a global argument is given at
// two levels.
type valueSource int

const (
	sourceDefault valueSource = iota + 1
	sourceEnv
	sourceCommandLine
)

// clapIdent is how the command line named an argument (clap's Identifier).
type clapIdent int

const (
	identNone clapIdent = iota
	identShort
	identLong
	identIndex
)

// matchedArg is one entry of a command's matcher: an argument or a group
// the command line, the environment or a default gave.
type matchedArg struct {
	id string
	// arg is nil for a group.
	arg    *clapArg
	source valueSource
	raw    []string
}

// pendingArg is the argument whose values are being collected.
type pendingArg struct {
	arg   *clapArg
	ident clapIdent
	raw   []string
}

// argMatcher is clap's ArgMatcher for one command level: what was given, in
// the order it was first given.
type argMatcher struct {
	entries []*matchedArg
	pending *pendingArg
	// subcommand is whether a subcommand followed.
	subcommand bool
}

func (m *argMatcher) get(id string) *matchedArg {
	for _, entry := range m.entries {
		if entry.id == id {
			return entry
		}
	}
	return nil
}

// remove drops id's entry and reports whether there was one.
func (m *argMatcher) remove(id string) bool {
	for index, entry := range m.entries {
		if entry.id == id {
			m.entries = slices.Delete(m.entries, index, index+1)
			return true
		}
	}
	return false
}

// start is clap's start_custom_arg and start_custom_group for one id.
func (m *argMatcher) start(id string, arg *clapArg, source valueSource) *matchedArg {
	entry := m.get(id)
	if entry == nil {
		entry = &matchedArg{id: id, arg: arg}
		m.entries = append(m.entries, entry)
	}
	entry.source = max(entry.source, source)
	return entry
}

// explicit is clap's check_explicit(IsPresent): given by the command line or
// the environment, not by a default.
func (m *argMatcher) explicit(id string) bool {
	entry := m.get(id)
	return entry != nil && entry.source != sourceDefault
}

// explicitEntries is the entries given explicitly, in matcher order.
func (m *argMatcher) explicitEntries() []*matchedArg {
	var entries []*matchedArg
	for _, entry := range m.entries {
		if entry.source != sourceDefault {
			entries = append(entries, entry)
		}
	}
	return entries
}

// clapParser reads one command level.
type clapParser struct {
	cmd  *cobra.Command
	meta *clapCommand
	// args is the command's arguments in clap's order: its own, the global
	// ones it inherits, `--help`, and on the root `--version`.
	args   []*clapArg
	groups []clapGroup
}

// parserOf is the parser of cmd.
func parserOf(cmd *cobra.Command) *clapParser {
	meta := clapOf(cmd)
	parser := &clapParser{cmd: cmd, meta: meta, args: meta.allArgs(), groups: meta.allGroups()}
	parser.args = append(parser.args, &clapArg{id: "help", long: "help", short: "h", builtin: clapHelp, order: clapLastOrder})
	if cmd.Version != "" {
		parser.args = append(parser.args, &clapArg{id: "version", long: "version", short: "V", builtin: clapVersion, order: clapLastOrder})
	}
	return parser
}

func (p *clapParser) find(id string) *clapArg {
	for _, arg := range p.args {
		if arg.id == id {
			return arg
		}
	}
	return nil
}

func (p *clapParser) findGroup(id string) (clapGroup, bool) {
	for _, group := range p.groups {
		if group.id == id {
			return group, true
		}
	}
	return clapGroup{}, false
}

// groupsFor is the groups arg is a member of, in declaration order.
func (p *clapParser) groupsFor(id string) []clapGroup {
	var groups []clapGroup
	for _, group := range p.groups {
		if slices.Contains(group.args, id) {
			groups = append(groups, group)
		}
	}
	return groups
}

func (p *clapParser) findLong(long string) *clapArg {
	for _, arg := range p.args {
		if arg.positional() {
			continue
		}
		if arg.long == long || slices.Contains(arg.aliases, long) {
			return arg
		}
	}
	return nil
}

func (p *clapParser) findShort(short string) *clapArg {
	for _, arg := range p.args {
		if !arg.positional() && arg.short != "" && arg.short == short {
			return arg
		}
	}
	return nil
}

// longs is every long name the command takes, in keymap order.
func (p *clapParser) longs() []string {
	var longs []string
	for _, arg := range p.args {
		if arg.positional() {
			continue
		}
		if arg.long != "" {
			longs = append(longs, arg.long)
		}
		longs = append(longs, arg.aliases...)
	}
	return longs
}

// positionalAt is the positional argument with the 1-based index.
func (p *clapParser) positionalAt(index int) *clapArg {
	for _, arg := range p.args {
		if arg.index == index {
			return arg
		}
	}
	return nil
}

func (p *clapParser) hasPositionals() bool {
	return slices.ContainsFunc(p.args, (*clapArg).positional)
}

// subcommands is cmd's subcommands; clap's own `help` is not among them.
func (p *clapParser) subcommands() []*cobra.Command { return p.cmd.Commands() }

func (p *clapParser) hasSubcommands() bool { return len(p.subcommands()) > 0 }

// possibleSubcommand is the subcommand name names, by its name or an alias.
// A command with subcommands also has clap's `help`, reported by isHelp.
func (p *clapParser) possibleSubcommand(name string) (child *cobra.Command, isHelp bool) {
	for _, candidate := range p.subcommands() {
		if candidate.Name() == name || slices.Contains(candidate.Aliases, name) {
			return candidate, false
		}
	}
	return nil, name == "help" && p.hasSubcommands()
}

// allSubcommandNames is every subcommand name and alias, `help` last.
func (p *clapParser) allSubcommandNames() []string {
	var names []string
	for _, child := range p.subcommands() {
		names = append(names, child.Name())
		names = append(names, child.Aliases...)
	}
	if len(names) > 0 {
		names = append(names, "help")
	}
	return names
}

// clapDisplay is the command line asking for the help or the version, which
// clap answers on standard output with status 0.
type clapDisplay struct {
	// command is the command whose help was asked for.
	command *cobra.Command
	// long chooses the long help (`--help`, `mj help <command>`).
	long bool
	// version prints the version instead.
	version bool
	// helpOfHelp prints the help of command's own `help` subcommand.
	helpOfHelp bool
}

func (d *clapDisplay) Error() string { return "the command line asked for help or the version" }

// text is what the request prints.
func (d *clapDisplay) text() string {
	var b strings.Builder
	switch {
	case d.version:
		fmt.Fprintf(&b, "%s %s\n", d.command.Name(), d.command.Version)
	case d.helpOfHelp:
		fmt.Fprintf(&b, "%s\n\n%s\n\n%s\n  [COMMAND]...  %s\n", l10n.T("Print this message or the help of the given subcommand(s)"), helpSubcommandUsage(d.command), l10n.T("Arguments:"), l10n.T("Print help for the subcommand(s)")) //l10n:ignore the layout around messages that are already translated; [COMMAND] is a placeholder name
	default:
		writeHelp(&b, d.command, d.long)
	}
	return b.String()
}

// helpSubcommandUsage is the usage of parent's `help` subcommand.
func helpSubcommandUsage(parent *cobra.Command) string {
	return l10n.T("Usage:") + " " + commandPath(parent) + " help [COMMAND]..."
}

// clapLevel is one command level of a parsed command line.
type clapLevel struct {
	parser  *clapParser
	matcher *argMatcher
}

// clapParse reads args (without the program name) as clap's
// try_get_matches_from does and returns the command they name, whose
// arguments have been stored through their value parsers. The error is a
// *UsageError, a *helpRequested, or a *clapDisplay for `--help` and
// `--version`.
func clapParse(root *cobra.Command, args []string) (*cobra.Command, error) {
	var levels []*clapLevel
	if err := parserOf(root).getMatches(args, 0, &levels); err != nil {
		return nil, err
	}
	propagateGlobals(levels)
	return levels[len(levels)-1].parser.cmd, nil
}

// propagateGlobals is clap's propagate_globals: a global argument given at
// several levels has, at every level, the value of the deepest level that
// gave it, unless a level above took it from a better source (the command
// line over the environment over a default). The value parsers stored each
// level's value as it was read; the winning one is stored last.
func propagateGlobals(levels []*clapLevel) {
	for index, level := range levels {
		for _, arg := range level.parser.meta.args {
			if !arg.global {
				continue
			}
			var winner *matchedArg
			for _, lower := range levels[index:] {
				if entry := lower.matcher.get(arg.id); entry != nil && (winner == nil || winner.source <= entry.source) {
					winner = entry
				}
			}
			if winner == nil {
				continue
			}
			for _, raw := range winner.raw {
				// Each value passed its parser when it was read.
				_ = arg.store(raw)
			}
		}
	}
}

// getMatches is clap's get_matches_with for one level and the levels below
// it: the argument loop, the environment, the defaults, then validation.
func (p *clapParser) getMatches(raw []string, at int, levels *[]*clapLevel) error {
	matcher := &argMatcher{}
	*levels = append(*levels, &clapLevel{parser: p, matcher: matcher})
	if err := p.parse(matcher, raw, at, levels); err != nil {
		return err
	}
	if err := p.resolvePending(matcher); err != nil {
		return err
	}
	if err := p.addEnv(matcher); err != nil {
		return err
	}
	if err := p.addDefaults(matcher); err != nil {
		return err
	}
	return p.validate(matcher)
}

// parseState is clap's ParseState: nothing awaited, an option awaiting its
// value, or a positional taking further values.
type parseState int

const (
	stateValuesDone parseState = iota
	stateOpt
	statePos
)

// parse is clap's Parser::parse: the loop over the command line's words.
func (p *clapParser) parse(matcher *argMatcher, raw []string, at int, levels *[]*clapLevel) error {
	var subcommand *cobra.Command
	state := stateValuesDone
	// awaited is the argument of stateOpt and statePos.
	var awaited *clapArg
	posCounter := 1
	// validArgFound is whether any argument was met.
	validArgFound := false
	// trailingValues is whether `--` passed: only positionals follow.
	trailingValues := false

	for at < len(raw) {
		token := raw[at]
		at++
		if !trailingValues {
			if state == stateValuesDone {
				child, isHelp := p.possibleSubcommand(token)
				if isHelp {
					return p.parseHelpSubcommand(raw[at:])
				}
				if child != nil {
					subcommand = child
					break
				}
			}
			switch {
			case token == "--":
				if state == stateValuesDone || !awaited.allowHyphenValues {
					trailingValues = true
					continue
				}
				// A value of the argument being read.
			case clapIsLong(token):
				name, value, hasValue := strings.Cut(token[2:], "=")
				result, err := p.parseLongArg(matcher, name, value, hasValue, state, awaited, posCounter, &validArgFound)
				if err != nil {
					return err
				}
				switch result.kind {
				case resultValuesDone:
					state, awaited = stateValuesDone, nil
					continue
				case resultOpt:
					state, awaited = stateOpt, result.arg
					continue
				case resultNoMatchingArg:
					_ = p.resolvePending(matcher)
					return p.didYouMeanError(result.name, matcher, raw[at:], trailingValues)
				case resultUnneededAttachedValue:
					_ = p.resolvePending(matcher)
					return &UsageError{
						Kind:    ErrorKindTooManyValues,
						Message: l10n.F("unexpected value '%s' for '%s' found; no more were expected", value, result.arg.display(result.arg.required)),
						Command: p.cmd,
						usage:   p.usage(p.requiredGraph(), result.used),
					}
				case resultMaybeHyphenValue:
				}
			case clapIsShort(token):
				result, err := p.parseShortArg(matcher, token[1:], state, awaited, posCounter, &validArgFound)
				if err != nil {
					return err
				}
				switch result.kind {
				case resultValuesDone:
					state, awaited = stateValuesDone, nil
					continue
				case resultOpt:
					state, awaited = stateOpt, result.arg
					continue
				case resultNoMatchingArg:
					_ = p.resolvePending(matcher)
					return p.unknownArgument(result.name, "", "", !trailingValues && p.hasPositionals(), p.helpUsage())
				case resultMaybeHyphenValue, resultUnneededAttachedValue:
				}
			}
			if state == stateOpt {
				// The value of the option before it; an option takes one.
				matcher.pending.raw = append(matcher.pending.raw, token)
				state, awaited = stateValuesDone, nil
				continue
			}
		}

		arg := p.positionalAt(posCounter)
		if arg == nil {
			_ = p.resolvePending(matcher)
			return p.matchArgError(token, trailingValues)
		}
		if arg.trailingVarArg {
			trailingValues = true
		}
		if matcher.pending == nil || matcher.pending.arg != arg || !arg.multiple {
			if err := p.resolvePending(matcher); err != nil {
				return err
			}
		}
		if matcher.pending == nil {
			matcher.pending = &pendingArg{arg: arg, ident: identIndex}
		}
		matcher.pending.raw = append(matcher.pending.raw, token)
		if arg.multiple {
			state, awaited = statePos, arg
		} else {
			posCounter++
			state, awaited = stateValuesDone, nil
		}
		validArgFound = true
	}

	if subcommand != nil {
		matcher.subcommand = true
		return parserOf(subcommand).getMatches(raw, at, levels)
	}
	return nil
}

// clapIsLong is clap_lex's is_long: `--name`, not the `--` escape.
func clapIsLong(token string) bool { return strings.HasPrefix(token, "--") && token != "--" }

// clapIsShort is clap_lex's is_short: `-x`, not `-` alone.
func clapIsShort(token string) bool {
	return strings.HasPrefix(token, "-") && token != "-" && !strings.HasPrefix(token, "--")
}

// parseResultKind is clap's ParseResult, the variants mj's arguments reach.
type parseResultKind int

const (
	resultValuesDone parseResultKind = iota
	resultOpt
	resultMaybeHyphenValue
	resultNoMatchingArg
	resultUnneededAttachedValue
)

type parseResult struct {
	kind parseResultKind
	// arg is the option awaiting its value, or the flag given a value.
	arg *clapArg
	// name is the argument no command takes.
	name string
	// used is the arguments the usage of a refused attached value names.
	used []string
}

// takesHyphenValues is whether the positional at index reads a hyphenated
// word as its value.
func (p *clapParser) takesHyphenValues(index int) bool {
	arg := p.positionalAt(index)
	return arg != nil && arg.allowHyphenValues
}

// parseLongArg is clap's parse_long_arg.
func (p *clapParser) parseLongArg(matcher *argMatcher, name, value string, hasValue bool, state parseState, awaited *clapArg, posCounter int, validArgFound *bool) (parseResult, error) {
	if state != stateValuesDone && awaited.allowHyphenValues {
		return parseResult{kind: resultMaybeHyphenValue}, nil
	}
	arg := p.findLong(name)
	switch {
	case arg == nil && p.takesHyphenValues(posCounter):
		return parseResult{kind: resultMaybeHyphenValue}, nil
	case arg == nil:
		return parseResult{kind: resultNoMatchingArg, name: name}, nil
	}
	*validArgFound = true
	if arg.takesValue() {
		return p.parseOptValue(identLong, value, hasValue, arg, matcher)
	}
	if hasValue {
		required := p.requiredGraph()
		var used []string
		for _, entry := range matcher.explicitEntries() {
			// A group stays; an argument does unless it is hidden or
			// already named as required.
			if entry.arg == nil || !(entry.arg.hidden || slices.Contains(required, entry.id)) {
				used = append(used, entry.id)
			}
		}
		return parseResult{kind: resultUnneededAttachedValue, arg: arg, used: append(used, arg.id)}, nil
	}
	return p.react(identLong, sourceCommandLine, arg, nil, matcher)
}

// parseShortArg is clap's parse_short_arg over the letters after the `-`.
func (p *clapParser) parseShortArg(matcher *argMatcher, cluster string, state parseState, awaited *clapArg, posCounter int, validArgFound *bool) (parseResult, error) {
	if state != stateValuesDone && awaited.allowHyphenValues {
		return parseResult{kind: resultMaybeHyphenValue}, nil
	}
	if p.takesHyphenValues(posCounter) {
		for _, letter := range cluster {
			if p.findShort(string(letter)) == nil {
				return parseResult{kind: resultMaybeHyphenValue}, nil
			}
		}
	}
	result := parseResult{kind: resultValuesDone}
	for offset, letter := range cluster {
		arg := p.findShort(string(letter))
		if arg == nil {
			return parseResult{kind: resultNoMatchingArg, name: "-" + string(letter)}, nil
		}
		*validArgFound = true
		if !arg.takesValue() {
			reacted, err := p.react(identShort, sourceCommandLine, arg, nil, matcher)
			if err != nil {
				return parseResult{}, err
			}
			result = reacted
			continue
		}
		// What follows the letter is its value: `-ivalue`, `-i=value`.
		attached := cluster[offset+len(string(letter)):]
		hasValue := attached != ""
		if rest, ok := strings.CutPrefix(attached, "="); ok {
			attached = rest
		}
		return p.parseOptValue(identShort, attached, hasValue, arg, matcher)
	}
	return result, nil
}

// parseOptValue is clap's parse_opt_value: an attached value is the
// option's; otherwise the option waits for the next word.
func (p *clapParser) parseOptValue(ident clapIdent, value string, hasValue bool, arg *clapArg, matcher *argMatcher) (parseResult, error) {
	if hasValue {
		return p.react(ident, sourceCommandLine, arg, []string{value}, matcher)
	}
	if err := p.resolvePending(matcher); err != nil {
		return parseResult{}, err
	}
	matcher.pending = &pendingArg{arg: arg, ident: ident}
	return parseResult{kind: resultOpt, arg: arg}, nil
}

// resolvePending is clap's resolve_pending: the argument whose values were
// being collected takes them.
func (p *clapParser) resolvePending(matcher *argMatcher) error {
	pending := matcher.pending
	if pending == nil {
		return nil
	}
	matcher.pending = nil
	_, err := p.react(pending.ident, sourceCommandLine, pending.arg, pending.raw, matcher)
	return err
}

// react is clap's Parser::react: what an argument does with the values it
// was given.
func (p *clapParser) react(ident clapIdent, source valueSource, arg *clapArg, raw []string, matcher *argMatcher) (parseResult, error) {
	if err := p.resolvePending(matcher); err != nil {
		return parseResult{}, err
	}
	action := arg.action()
	if source == sourceCommandLine && len(raw) == 0 && (action == clapSet || action == clapAppend) {
		// verify_num_args: an option or positional takes at least one value.
		return parseResult{}, p.emptyValue(arg)
	}
	if arg.delimiter != "" {
		var split []string
		for _, value := range raw {
			split = append(split, strings.Split(value, arg.delimiter)...)
		}
		raw = split
	}
	switch action {
	case clapSet, clapSetTrue:
		if action == clapSetTrue && len(raw) == 0 {
			raw = []string{"true"}
		}
		if matcher.remove(arg.id) {
			shown := arg.display(arg.required)
			return parseResult{}, &UsageError{
				Kind:    ErrorKindArgumentConflict,
				Message: l10n.F("the argument '%s' cannot be used multiple times", shown),
				Command: p.cmd,
				usage:   p.helpUsage(),
			}
		}
	case clapAppend:
	case clapHelp:
		return parseResult{}, &clapDisplay{command: p.cmd, long: ident != identShort}
	case clapVersion:
		return parseResult{}, &clapDisplay{command: p.cmd, version: true}
	}
	entry := p.startArg(matcher, arg, source)
	for _, value := range raw {
		if err := p.parseValue(arg, value); err != nil {
			return parseResult{}, err
		}
		entry.raw = append(entry.raw, value)
	}
	return parseResult{kind: resultValuesDone}, nil
}

// startArg is clap's start_custom_arg: arg enters the matcher, and so does
// each group it is a member of when its value is not a default.
func (p *clapParser) startArg(matcher *argMatcher, arg *clapArg, source valueSource) *matchedArg {
	entry := matcher.start(arg.id, arg, source)
	if source != sourceDefault {
		for _, group := range p.groupsFor(arg.id) {
			matcher.start(group.id, nil, source)
		}
	}
	return entry
}

// emptyValue is clap's empty_value: an argument given no value, naming the
// values it takes.
func (p *clapParser) emptyValue(arg *clapArg) error {
	message := l10n.F("a value is required for '%s' but none was supplied", arg.display(arg.required))
	if len(arg.possible) > 0 {
		message += "\n  " + l10n.F("[possible values: %s]", strings.Join(arg.possible, ", "))
	}
	return &UsageError{Kind: ErrorKindInvalidValue, Message: message, Command: p.cmd}
}

// parseValue runs arg's value parser on one value, which stores it.
func (p *clapParser) parseValue(arg *clapArg, raw string) error {
	shown := arg.display(arg.required)
	invalidValue := func(possible []string) error {
		// clap's invalid_value; an empty value reads as none supplied.
		message := l10n.F("invalid value '%s' for '%s'", raw, shown)
		if raw == "" {
			message = l10n.F("a value is required for '%s' but none was supplied", shown)
		}
		invalid := &UsageError{
			Kind:    ErrorKindInvalidValue,
			Message: message + "\n  " + l10n.F("[possible values: %s]", strings.Join(possible, ", ")),
			Command: p.cmd,
		}
		if similar := clapDidYouMean(raw, possible); len(similar) > 0 {
			invalid.similarKind, invalid.similar = similarValue, similar[len(similar)-1:]
		}
		return invalid
	}
	switch {
	case arg.action() == clapSetTrue:
		// clap's BoolValueParser, which a flag's environment variable meets.
		if raw != "true" && raw != "false" {
			return invalidValue([]string{"true", "false"})
		}
	case len(arg.possible) > 0:
		if !slices.Contains(arg.possible, raw) {
			return invalidValue(arg.possible)
		}
	case arg.refusesEmpty && raw == "":
		return &UsageError{Kind: ErrorKindInvalidValue, Message: l10n.F("a value is required for '%s' but none was supplied", shown), Command: p.cmd}
	}
	if err := arg.store(raw); err != nil {
		return &UsageError{Kind: ErrorKindValueValidation, Message: l10n.F("invalid value '%s' for '%s': %s", raw, shown, err), Command: p.cmd}
	}
	return nil
}

// addEnv is clap's add_env: an argument the command line did not give takes
// its environment variable's value, when the variable is set.
func (p *clapParser) addEnv(matcher *argMatcher) error {
	for _, arg := range p.args {
		if arg.env == "" || matcher.get(arg.id) != nil {
			continue
		}
		value, set := os.LookupEnv(arg.env)
		if !set {
			continue
		}
		if _, err := p.react(identNone, sourceEnv, arg, []string{value}, matcher); err != nil {
			return err
		}
	}
	return nil
}

// addDefaults is clap's add_defaults.
func (p *clapParser) addDefaults(matcher *argMatcher) error {
	for _, arg := range p.args {
		if arg.defaultValue == nil || matcher.get(arg.id) != nil {
			continue
		}
		if _, err := p.react(identNone, sourceDefault, arg, []string{*arg.defaultValue}, matcher); err != nil {
			return err
		}
	}
	return nil
}

// parseHelpSubcommand is clap's parse_help_subcommand: `help` followed by
// the path of the command whose long help to print.
func (p *clapParser) parseHelpSubcommand(names []string) error {
	target := p.cmd
	// helpOf is the command whose own `help` subcommand the path reached.
	var helpOf *cobra.Command
	for _, name := range names {
		if helpOf != nil {
			// clap's `help` has no subcommands and no help flag to point at.
			return &UsageError{
				Kind:    ErrorKindInvalidSubcommand,
				Message: l10n.F("unrecognized subcommand '%s'", name),
				Command: helpOf,
				usage:   helpSubcommandUsage(helpOf),
				noHint:  true,
			}
		}
		parser := parserOf(target)
		child, isHelp := parser.possibleSubcommand(name)
		switch {
		case isHelp:
			helpOf = target
		case child != nil:
			target = child
		default:
			return &UsageError{
				Kind:    ErrorKindInvalidSubcommand,
				Message: l10n.F("unrecognized subcommand '%s'", name),
				Command: target,
				usage:   parser.helpUsage(),
			}
		}
	}
	if helpOf != nil {
		return &clapDisplay{command: helpOf, helpOfHelp: true}
	}
	return &clapDisplay{command: target, long: true}
}

// matchArgError is clap's match_arg_error: a word that is no positional of
// the command.
func (p *clapParser) matchArgError(token string, trailingValues bool) error {
	if trailingValues {
		if child, isHelp := p.possibleSubcommand(token); child != nil || isHelp {
			return &UsageError{
				Kind:    ErrorKindUnknownArgument,
				Message: l10n.F("unexpected argument '%s' found", token),
				Command: p.cmd,
				tips:    []string{l10n.F("subcommand '%s' exists; to use it, remove the '--' before it", token)},
				usage:   p.helpUsage(),
			}
		}
	}
	suggestedTrailingArg := !trailingValues && p.hasPositionals() && (clapIsLong(token) || clapIsShort(token))
	if p.hasSubcommands() {
		if candidates := clapDidYouMean(token, p.allSubcommandNames()); len(candidates) > 0 {
			invalid := &UsageError{
				Kind:        ErrorKindInvalidSubcommand,
				Message:     l10n.F("unrecognized subcommand '%s'", token),
				Command:     p.cmd,
				similarKind: similarSubcommand,
				similar:     candidates,
				usage:       p.helpUsage(),
			}
			if suggestedTrailingArg {
				invalid.tips = []string{l10n.F("to pass '%s' as a value, use '%s -- %s'", token, commandPath(p.cmd), token)}
			}
			return invalid
		}
		if !p.hasPositionals() {
			return &UsageError{
				Kind:    ErrorKindInvalidSubcommand,
				Message: l10n.F("unrecognized subcommand '%s'", token),
				Command: p.cmd,
				usage:   p.helpUsage(),
			}
		}
	}
	return p.unknownArgument(token, "", "", suggestedTrailingArg, p.helpUsage())
}

// unknownArgument is clap's unknown_argument. similar is a long option of
// this command the argument resembles; with similarIn, one of that
// subcommand.
func (p *clapParser) unknownArgument(name, similar, similarIn string, suggestedTrailingArg bool, usage string) error {
	unknown := &UsageError{
		Kind:    ErrorKindUnknownArgument,
		Message: l10n.F("unexpected argument '%s' found", name),
		Command: p.cmd,
		usage:   usage,
	}
	if suggestedTrailingArg {
		unknown.tips = append(unknown.tips, l10n.F("to pass '%s' as a value, use '-- %s'", name, name))
	}
	switch {
	case similar != "" && similarIn != "":
		unknown.tips = append(unknown.tips, l10n.F("'%s %s' exists", similarIn, similar))
	case similar != "":
		unknown.similarKind, unknown.similar = similarArgument, []string{similar}
	}
	return unknown
}

// didYouMeanError is clap's did_you_mean_error: a long option no command
// takes, with the option of this command, or of a subcommand named later on
// the command line, that it resembles.
func (p *clapParser) didYouMeanError(name string, matcher *argMatcher, remaining []string, trailingValues bool) error {
	similar, similarIn := "", ""
	if candidates := clapDidYouMean(name, p.longs()); len(candidates) > 0 {
		similar = candidates[len(candidates)-1]
	} else {
		best := -1
		for _, child := range p.subcommands() {
			candidates := clapDidYouMean(name, parserOf(child).longs())
			score := slices.Index(remaining, child.Name())
			if len(candidates) == 0 || score < 0 {
				continue
			}
			if best < 0 || score < best {
				best, similar, similarIn = score, candidates[len(candidates)-1], child.Name()
			}
		}
	}
	// The resembled option joins the matcher, so the usage names it.
	if similar != "" {
		if arg := p.findLong(similar); arg != nil {
			p.startArg(matcher, arg, sourceCommandLine)
		}
	}
	var used []string
	for _, entry := range matcher.explicitEntries() {
		if entry.arg != nil && !entry.arg.hidden {
			used = append(used, entry.id)
		}
	}
	takesRest := slices.ContainsFunc(p.args, func(arg *clapArg) bool { return arg.positional() && arg.trailingVarArg })
	suggestedTrailingArg := (similar == "" || takesRest) && !trailingValues && p.hasPositionals()
	if similar != "" {
		similar = "--" + similar
	}
	return p.unknownArgument("--"+name, similar, similarIn, suggestedTrailingArg, p.usage(p.requiredGraph(), used))
}

// validate is clap's Validator::validate.
func (p *clapParser) validate(matcher *argMatcher) error {
	if !matcher.subcommand && p.meta.subcommandRequired {
		// clap's derive sets arg_required_else_help with a required
		// subcommand: nothing given prints the help.
		if len(matcher.explicitEntries()) == 0 {
			return &helpRequested{command: p.cmd}
		}
		return &UsageError{
			Kind:    ErrorKindMissingSubcommand,
			Message: l10n.F("'%s' requires a subcommand but one was not provided", commandPath(p.cmd)) + "\n  " + l10n.F("[subcommands: %s]", strings.Join(p.allSubcommandNames(), ", ")),
			Command: p.cmd,
			usage:   p.helpUsage(),
		}
	}
	// potential is clap's Conflicts: what each given argument or group
	// conflicts with directly.
	potential := map[string][]string{}
	for _, entry := range matcher.explicitEntries() {
		potential[entry.id] = p.directConflicts(entry.id)
	}
	if err := p.validateConflicts(matcher, potential); err != nil {
		return err
	}
	return p.validateRequired(matcher, potential)
}

// directConflicts is clap's gather_direct_conflicts: an argument's own
// conflicts and the other members of each group it is in that takes one
// member.
func (p *clapParser) directConflicts(id string) []string {
	arg := p.find(id)
	if arg == nil {
		return nil
	}
	conflicts := slices.Clone(arg.conflicts)
	for _, group := range p.groupsFor(id) {
		if group.multiple {
			continue
		}
		for _, member := range group.args {
			if member != id {
				conflicts = append(conflicts, member)
			}
		}
	}
	return conflicts
}

// gatherConflicts is clap's Conflicts::gather_conflicts: the given
// arguments and groups id conflicts with, either way round.
func (p *clapParser) gatherConflicts(matcher *argMatcher, potential map[string][]string, id string) []string {
	own, known := potential[id]
	if !known {
		own = p.directConflicts(id)
	}
	var conflicts []string
	for _, entry := range matcher.explicitEntries() {
		if entry.id == id {
			continue
		}
		if slices.Contains(own, entry.id) {
			conflicts = append(conflicts, entry.id)
		}
		if slices.Contains(potential[entry.id], id) {
			conflicts = append(conflicts, entry.id)
		}
	}
	return conflicts
}

// validateConflicts is clap's validate_conflicts: in matcher order, the
// first argument given with one it conflicts with.
func (p *clapParser) validateConflicts(matcher *argMatcher, potential map[string][]string) error {
	for _, entry := range matcher.explicitEntries() {
		if entry.arg == nil {
			continue
		}
		gathered := p.gatherConflicts(matcher, potential, entry.id)
		if len(gathered) == 0 {
			continue
		}
		// A conflicting group stands for every argument in it.
		var conflicting []string
		for _, id := range gathered {
			if group, ok := p.findGroup(id); ok {
				for _, member := range group.args {
					conflicting = appendUnique(conflicting, member)
				}
			} else {
				conflicting = appendUnique(conflicting, id)
			}
		}
		var message string
		if len(conflicting) == 1 {
			other := p.find(conflicting[0])
			message = l10n.F("the argument '%s' cannot be used with '%s'", entry.arg.display(entry.arg.required), other.display(other.required))
		} else {
			message = l10n.F("the argument '%s' cannot be used with:", entry.arg.display(entry.arg.required))
			for _, id := range conflicting {
				other := p.find(id)
				message += "\n  " + other.display(other.required)
			}
		}
		// The usage names what was given apart from the conflicting
		// arguments, after what those require.
		var used []string
		for _, given := range matcher.explicitEntries() {
			if given.arg != nil && !given.arg.hidden && !slices.Contains(conflicting, given.id) {
				used = append(used, given.id)
			}
		}
		var shown []string
		for _, id := range used {
			for _, requirement := range p.find(id).requires {
				if !slices.Contains(used, requirement) && !slices.Contains(conflicting, requirement) {
					shown = append(shown, requirement)
				}
			}
		}
		return &UsageError{
			Kind:    ErrorKindArgumentConflict,
			Message: message,
			Command: p.cmd,
			usage:   p.usage(p.requiredGraph(), append(shown, used...)),
		}
	}
	return nil
}

// requiredGraph is clap's required_graph: the required arguments, then the
// required groups.
func (p *clapParser) requiredGraph() []string {
	var required []string
	for _, arg := range p.args {
		if arg.required {
			required = appendUnique(required, arg.id)
		}
	}
	for _, group := range p.groups {
		if group.required {
			required = appendUnique(required, group.id)
		}
	}
	return required
}

// unrollRequires is every argument id requires, directly or through what it
// requires (clap's unroll_arg_requires).
func (p *clapParser) unrollRequires(id string) []string {
	var required []string
	processed := map[string]bool{}
	pending := []string{id}
	for len(pending) > 0 {
		current := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if processed[current] {
			continue
		}
		processed[current] = true
		arg := p.find(current)
		if arg == nil {
			continue
		}
		for _, requirement := range arg.requires {
			if other := p.find(requirement); other != nil && len(other.requires) > 0 {
				pending = append(pending, requirement)
			}
			required = append(required, requirement)
		}
	}
	return required
}

// unrolled is each required id after what it requires.
func (p *clapParser) unrolled(required []string) []string {
	var ids []string
	for _, id := range required {
		ids = append(ids, p.unrollRequires(id)...)
		ids = append(ids, id)
	}
	return ids
}

// validateRequired is clap's validate_required: the required arguments and
// groups, what the given arguments require, then the arguments required on
// a condition, each that was not given.
func (p *clapParser) validateRequired(matcher *argMatcher, potential map[string][]string) error {
	required := p.requiredGraph()
	// gather_requires: what each given argument requires.
	for _, entry := range matcher.explicitEntries() {
		if entry.arg == nil {
			continue
		}
		for _, requirement := range p.unrollRequires(entry.id) {
			required = appendUnique(required, requirement)
		}
	}
	var missing []string
	highestIndex := 0
	note := func(arg *clapArg) {
		missing = append(missing, arg.id)
		highestIndex = max(highestIndex, arg.index)
	}
	for _, id := range required {
		if matcher.explicit(id) {
			continue
		}
		if arg := p.find(id); arg != nil {
			// A required argument may be left out when something given
			// conflicts with it or with a group it is in.
			excused := len(p.gatherConflicts(matcher, potential, id)) > 0
			for _, group := range p.groupsFor(id) {
				excused = excused || len(p.gatherConflicts(matcher, potential, group.id)) > 0
			}
			if !excused {
				note(arg)
			}
		} else if group, ok := p.findGroup(id); ok {
			if !slices.ContainsFunc(group.args, matcher.explicit) {
				missing = append(missing, id)
			}
		}
	}
	for _, arg := range p.args {
		if matcher.explicit(arg.id) {
			continue
		}
		conditional := false
		for _, condition := range arg.requiredIfEq {
			if other := matcher.get(condition[0]); other != nil && other.source != sourceDefault && slices.Contains(other.raw, condition[1]) {
				conditional = true
			}
		}
		if len(arg.requiredUnlessPresent) > 0 && !slices.ContainsFunc(arg.requiredUnlessPresent, matcher.explicit) {
			conditional = true
		}
		if conditional {
			note(arg)
		}
	}
	// The positionals before a missing one are named with it.
	for _, arg := range p.args {
		if arg.positional() && !matcher.explicit(arg.id) && arg.index < highestIndex {
			missing = append(missing, arg.id)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	// The message lists what is missing as clap's get_required_usage_from
	// orders it: options, then groups, then positionals.
	ids := append(p.unrolled(required), missing...)
	var groups []string
	members := map[string]bool{}
	for _, id := range ids {
		group, ok := p.findGroup(id)
		if !ok || slices.ContainsFunc(group.args, matcher.explicit) {
			continue
		}
		groups = appendUnique(groups, p.groupDisplay(group))
		for _, member := range group.args {
			members[member] = true
		}
	}
	var options []string
	positionals := map[int]string{}
	for _, id := range ids {
		arg := p.find(id)
		if arg == nil || members[id] || matcher.explicit(id) {
			continue
		}
		if arg.positional() {
			positionals[arg.index] = arg.value(true)
		} else {
			options = appendUnique(options, arg.display(true))
		}
	}
	lines := append(options, groups...)
	for _, index := range sortedIndexes(positionals) {
		lines = append(lines, positionals[index])
	}
	var used []string
	for _, entry := range matcher.explicitEntries() {
		if entry.arg != nil && !entry.arg.hidden {
			used = append(used, entry.id)
		}
	}
	return &UsageError{
		Kind:    ErrorKindMissingRequiredArgument,
		Message: l10n.T("the following required arguments were not provided:") + "\n  " + strings.Join(lines, "\n  "),
		Command: p.cmd,
		usage:   p.usage(required, append(used, missing...)),
	}
}

// groupDisplay is how clap names a group (format_group): its members
// between `<` and `>`, a positional by its value name alone.
func (p *clapParser) groupDisplay(group clapGroup) string {
	var names []string
	for _, id := range group.args {
		arg := p.find(id)
		switch {
		case arg == nil:
		case arg.positional():
			names = append(names, arg.valueName)
		default:
			names = append(names, arg.display(arg.required))
		}
	}
	return "<" + strings.Join(names, "|") + ">"
}

// helpUsage is the usage line of the command's help, which most errors
// print (clap's create_usage_with_title with no arguments used).
func (p *clapParser) helpUsage() string { return p.usage(p.requiredGraph(), nil) }

// usage is clap's create_usage_with_title: with nothing used, the help's
// usage; otherwise the "smart usage" of the arguments used, the required
// ones and every positional.
func (p *clapParser) usage(required, used []string) string {
	parts := []string{l10n.T("Usage:"), commandPath(p.cmd)}
	if len(used) == 0 && p.needsOptionsTag() {
		parts = append(parts, "[OPTIONS]")
	}

	// write_args: the required options and groups, the ones used, and
	// every positional, optional unless required or used.
	ids := append(p.unrolled(required), used...)
	var groups []string
	members := map[string]bool{}
	for _, id := range ids {
		if group, ok := p.findGroup(id); ok {
			groups = appendUnique(groups, p.groupDisplay(group))
			for _, member := range group.args {
				members[member] = true
			}
		}
	}
	var options []string
	positionals := map[int]string{}
	for _, id := range ids {
		arg := p.find(id)
		if arg == nil || members[id] {
			continue
		}
		if arg.positional() {
			positionals[arg.index] = arg.value(true)
		} else {
			options = appendUnique(options, arg.display(true))
		}
	}
	for _, arg := range p.args {
		if arg.positional() && !arg.hidden && !members[arg.id] {
			if _, ok := positionals[arg.index]; !ok {
				positionals[arg.index] = arg.value(false)
			}
		}
	}
	parts = append(parts, options...)
	parts = append(parts, groups...)
	for _, index := range sortedIndexes(positionals) {
		parts = append(parts, positionals[index])
	}

	switch {
	case len(used) > 0:
		if p.meta.subcommandRequired {
			parts = append(parts, "<COMMAND>")
		}
	case visibleSubcommands(p.cmd) != nil && p.meta.subcommandRequired:
		parts = append(parts, "<COMMAND>")
	case visibleSubcommands(p.cmd) != nil:
		parts = append(parts, "[COMMAND]")
	}
	return strings.Join(parts, " ")
}

// needsOptionsTag is clap's needs_options_tag: whether the help usage shows
// `[OPTIONS]`, for an option that is neither hidden nor required.
func (p *clapParser) needsOptionsTag() bool {
	for _, arg := range p.args {
		if arg.positional() || arg.builtin != 0 || arg.hidden || arg.required {
			continue
		}
		if slices.ContainsFunc(p.groupsFor(arg.id), func(group clapGroup) bool { return group.required }) {
			continue
		}
		return true
	}
	return false
}

func sortedIndexes(positionals map[int]string) []int {
	keys := make([]int, 0, len(positionals))
	for index := range positionals {
		keys = append(keys, index)
	}
	slices.Sort(keys)
	return keys
}

// appendUnique appends value unless it is there already, as clap's FlatSet
// does.
func appendUnique(values []string, value string) []string {
	if slices.Contains(values, value) {
		return values
	}
	return append(values, value)
}

// clapJaro is strsim's Jaro similarity over characters, which clap's
// suggestions use.
func clapJaro(a, b string) float64 {
	left, right := []rune(a), []rune(b)
	if len(left) == 0 && len(right) == 0 {
		return 1
	}
	if len(left) == 0 || len(right) == 0 {
		return 0
	}
	searchRange := max(max(len(left), len(right))/2-1, 0)
	leftFlags := make([]bool, len(left))
	rightFlags := make([]bool, len(right))
	matches := 0
	for i, letter := range left {
		low := max(i-searchRange, 0)
		high := min(len(right), i+searchRange+1)
		for j := low; j < high; j++ {
			if letter == right[j] && !rightFlags[j] {
				leftFlags[i], rightFlags[j] = true, true
				matches++
				break
			}
		}
	}
	if matches == 0 {
		return 0
	}
	transpositions, j := 0, 0
	for i, letter := range left {
		if !leftFlags[i] {
			continue
		}
		for !rightFlags[j] {
			j++
		}
		if letter != right[j] {
			transpositions++
		}
		j++
	}
	transpositions /= 2
	m := float64(matches)
	return (m/float64(len(left)) + m/float64(len(right)) + (m-float64(transpositions))/m) / 3
}

// clapDidYouMean is clap's did_you_mean: the candidates more than 0.7
// similar to value, least similar first, an equal one after those already
// found.
func clapDidYouMean(value string, candidates []string) []string {
	type scored struct {
		confidence float64
		name       string
	}
	var found []scored
	for _, candidate := range candidates {
		confidence := clapJaro(value, candidate)
		if confidence <= 0.7 {
			continue
		}
		position := len(found)
		for index, existing := range found {
			if existing.confidence > confidence {
				position = index
				break
			}
		}
		found = slices.Insert(found, position, scored{confidence, candidate})
	}
	names := make([]string, len(found))
	for index, entry := range found {
		names[index] = entry.name
	}
	return names
}
