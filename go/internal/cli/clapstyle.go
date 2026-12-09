// The command-line surface in the layout the Rust mj prints, so the Go
// build's help, usage and usage errors read the same. cobra holds the
// command tree; what clap knows about each command (its arguments and their
// display order, required and conflicting arguments, groups, value parsers)
// is declared here beside each command by the bind methods, with the help
// layout of clap_builder's help_template.rs. clapparse.go reads the command
// line against these declarations as clap's parser does.

package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/spf13/cobra"
)

// ErrorKind is clap's error::ErrorKind of a usage error: the variants of
// clap_builder 4.6 that mj's command line can produce, named as clap names
// them. Each is set where clap creates it (clap_builder's parser, validator
// and value parsers).
type ErrorKind int

const (
	// errorKindUnset is the zero value: a UsageError built without a kind.
	// Every error built in this package names one.
	errorKindUnset ErrorKind = iota
	// ErrorKindInvalidValue is a value outside an argument's possible
	// values, or an option given no value (clap's empty_value).
	ErrorKindInvalidValue
	// ErrorKindUnknownArgument is an option or positional no command takes.
	ErrorKindUnknownArgument
	// ErrorKindInvalidSubcommand is a word that names no subcommand.
	ErrorKindInvalidSubcommand
	// ErrorKindValueValidation is a value its argument's parser refused.
	ErrorKindValueValidation
	// ErrorKindTooManyValues is a value attached to a flag that takes none.
	ErrorKindTooManyValues
	// ErrorKindArgumentConflict is arguments given together that cannot be,
	// including one given twice.
	ErrorKindArgumentConflict
	// ErrorKindMissingRequiredArgument is a required argument not given.
	ErrorKindMissingRequiredArgument
	// ErrorKindMissingSubcommand is a command given arguments but not the
	// subcommand it requires.
	ErrorKindMissingSubcommand
	// ErrorKindDisplayHelp and ErrorKindDisplayVersion are the command line
	// asking for the help or the version, which clap returns as errors.
	ErrorKindDisplayHelp
	ErrorKindDisplayVersion
)

// String is the variant's name as Rust's Debug prints it.
func (k ErrorKind) String() string {
	switch k {
	case errorKindUnset:
		return "unset"
	case ErrorKindInvalidValue:
		return "InvalidValue"
	case ErrorKindUnknownArgument:
		return "UnknownArgument"
	case ErrorKindInvalidSubcommand:
		return "InvalidSubcommand"
	case ErrorKindValueValidation:
		return "ValueValidation"
	case ErrorKindTooManyValues:
		return "TooManyValues"
	case ErrorKindArgumentConflict:
		return "ArgumentConflict"
	case ErrorKindMissingRequiredArgument:
		return "MissingRequiredArgument"
	case ErrorKindMissingSubcommand:
		return "MissingSubcommand"
	case ErrorKindDisplayHelp:
		return "DisplayHelp"
	case ErrorKindDisplayVersion:
		return "DisplayVersion"
	}
	return fmt.Sprintf("ErrorKind(%d)", int(k))
}

// UsageError is a command-line mistake. It prints in clap's layout and exits 2.
type UsageError struct {
	// Kind is clap's ErrorKind of the mistake.
	Kind ErrorKind
	// Message is what went wrong, without the tips and usage that follow.
	Message string
	Command *cobra.Command
	// similarKind and similar are clap's "a similar <kind> exists" tip: the
	// subcommands, the argument or the value the mistake resembles.
	similarKind string
	similar     []string
	// tips are clap's other suggestions, one line each.
	tips []string
	// usage is the usage line clap prints for this error; empty for the
	// errors clap prints none for (a value it could not parse).
	usage string
	// noHint leaves out "For more information, try '--help'", as clap does
	// for its own `help` subcommand, which has no help flag.
	noHint bool
}

func (e *UsageError) Error() string { return e.Message }

// helpRequested is a command clap answers with its help on standard error
// and status 2: one whose required subcommand was not given.
type helpRequested struct{ command *cobra.Command }

func (e *helpRequested) Error() string {
	return fmt.Sprintf("'%s' requires a subcommand but one was not provided", e.command.CommandPath())
}

// clapTermWidth is the width clap lays help out for: the Rust build has no
// `wrap_help`, so clap never asks the terminal and assumes 100 columns.
const clapTermWidth = 100

// clapLastOrder is the display order of `--help` and `--version`, which
// clap adds without one and so sorts after every declared argument.
const clapLastOrder = 1 << 30

// clapArg is one argument as clap declares it.
type clapArg struct {
	// id is clap's id for the argument, the field name.
	id    string
	long  string
	short string
	// valueName is the placeholder of an option that takes a value, or of a
	// positional; empty for a flag.
	valueName string
	help      string
	env       string
	order     int
	// index is a positional's 1-based position; 0 for an option.
	index    int
	required bool
	multiple bool
	hidden   bool
	global   bool
	possible []string
	// possibleHelp is each possible value's help, "" for none: the doc
	// comments of a clap ValueEnum's variants.
	possibleHelp []string
	// aliases are the visible long aliases (`visible_alias`).
	aliases      []string
	defaultValue *string
	conflicts    []string
	requires     []string
	// requiredUnlessPresent names arguments any one of which lifts the
	// requirement.
	requiredUnlessPresent []string
	// requiredIfEq is (argument, value) pairs that make this one required.
	requiredIfEq [][2]string
	// parse checks and stores one value; its error follows clap's
	// "invalid value 'x' for '<arg>': " prefix.
	parse func(raw string) error
	// flagTarget is where a flag's value goes.
	flagTarget *bool
	// builtin is clapHelp or clapVersion for the arguments clap adds.
	builtin clapAction
	// delimiter splits each value given into several (`value_delimiter`).
	delimiter string
	// refusesEmpty is a path argument: clap's PathBufValueParser refuses an
	// empty value.
	refusesEmpty bool
	// allowHyphenValues reads a word that looks like an option as a value
	// (`allow_hyphen_values`).
	allowHyphenValues bool
	// trailingVarArg makes every word after the positional's first one its
	// value (`trailing_var_arg`).
	trailingVarArg bool
}

func (a *clapArg) positional() bool { return a.index > 0 }
func (a *clapArg) takesValue() bool { return a.valueName != "" }

// action is what the argument does when given.
func (a *clapArg) action() clapAction {
	switch {
	case a.builtin != 0:
		return a.builtin
	case !a.takesValue():
		return clapSetTrue
	case a.multiple:
		return clapAppend
	}
	return clapSet
}

// store keeps one value that passed the argument's checks.
func (a *clapArg) store(raw string) error {
	switch {
	case a.flagTarget != nil:
		*a.flagTarget = raw == "true"
	case a.parse != nil:
		return a.parse(raw)
	}
	return nil
}

// value is how clap names a positional's or option's values: `<NAME>`,
// `[NAME]` for an optional positional, with `...` when it takes several.
func (a *clapArg) value(required bool) string {
	rendered := "<" + a.valueName + ">"
	if a.positional() && !required {
		rendered = "[" + a.valueName + "]"
	}
	if a.positional() && a.multiple {
		rendered += "..."
	}
	return rendered
}

// display is clap's Display of an argument: `--session <SESSION>`,
// `--json`, `[TEXT]`. required chooses a positional's brackets.
func (a *clapArg) display(required bool) string {
	switch {
	case a.positional():
		return a.value(required)
	case a.long != "" && a.takesValue():
		return "--" + a.long + " " + a.value(true)
	case a.long != "":
		return "--" + a.long
	case a.takesValue():
		return "-" + a.short + " " + a.value(true)
	}
	return "-" + a.short
}

// spec is the argument as the help lists it, before its help text.
func (a *clapArg) spec() string {
	if a.positional() {
		return a.value(a.required)
	}
	var b strings.Builder
	switch {
	case a.short != "" && a.long != "":
		b.WriteString("-" + a.short + ", --" + a.long)
	case a.long != "":
		b.WriteString("    --" + a.long)
	default:
		b.WriteString("-" + a.short)
	}
	if a.takesValue() {
		b.WriteString(" " + a.value(true))
	}
	return b.String()
}

// sortKey is clap's option_sort_key, and positional_sort_key for a
// positional.
func (a *clapArg) sortKey() (int, string) {
	if a.positional() {
		return a.index, ""
	}
	switch {
	case a.short != "":
		suffix := "0"
		if a.short != strings.ToLower(a.short) {
			suffix = "1"
		}
		return a.order, strings.ToLower(a.short) + suffix
	case a.long != "":
		return a.order, a.long
	}
	return a.order, "{" + a.id
}

// specVals is what clap writes after the help text: the environment
// variable and its value, the default, the visible aliases, and the possible
// values unless the long help lists them with their own help. The long help
// puts each on its own line.
func (a *clapArg) specVals(useLong bool) string {
	var vals []string
	if a.env != "" {
		vals = append(vals, "[env: "+a.env+"="+os.Getenv(a.env)+"]")
	}
	if a.takesValue() && a.defaultValue != nil {
		// clap quotes a default that is empty or has white space.
		shown := *a.defaultValue
		if shown == "" || strings.ContainsFunc(shown, unicode.IsSpace) {
			shown = core.RustDebugString(shown)
		}
		vals = append(vals, "[default: "+shown+"]")
	}
	if len(a.aliases) > 0 {
		aliases := make([]string, len(a.aliases))
		for i, alias := range a.aliases {
			aliases[i] = "--" + alias
		}
		vals = append(vals, "[aliases: "+strings.Join(aliases, ", ")+"]")
	}
	if len(a.possible) > 0 && !a.longPossibleValues(useLong) {
		vals = append(vals, "[possible values: "+strings.Join(a.possible, ", ")+"]")
	}
	if useLong {
		return strings.Join(vals, "\n")
	}
	return strings.Join(vals, " ")
}

// showsPossibleValueHelp is whether any possible value has help (clap's
// PossibleValue::should_show_help on any of them).
func (a *clapArg) showsPossibleValueHelp() bool {
	return slices.ContainsFunc(a.possibleHelp, func(help string) bool { return help != "" })
}

// longPossibleValues is clap's use_long_pv: the long help lists the possible
// values one per line, with their help.
func (a *clapArg) longPossibleValues(useLong bool) bool {
	return useLong && a.showsPossibleValueHelp()
}

// clapGroup is a clap ArgGroup.
type clapGroup struct {
	id       string
	args     []string
	required bool
	multiple bool
}

// clapCommand is what clap knows about one command that cobra does not.
type clapCommand struct {
	cmd *cobra.Command
	// nextOrder is clap's current display order: every option and every
	// subcommand takes the next one, so a subcommand's own options sort
	// after the subcommands it declared first.
	nextOrder int
	args      []*clapArg
	groups    []clapGroup
	// subcommandRequired makes a missing subcommand print the help.
	subcommandRequired bool
	// run runs the command once its command line passed clap's checks; nil
	// for a command that only holds subcommands.
	run func() error
	// flattened is the argument structs flattened into the command, each
	// with the arguments it declares, and flattening the one being
	// declared. clap's derive gives every argument struct a group of its
	// own arguments, and none to a struct that flattens another.
	flattened  []clapGroup
	flattening string
}

var clapCommands sync.Map

// clapOf is the clap metadata of cmd, created on first use.
func clapOf(cmd *cobra.Command) *clapCommand {
	if existing, ok := clapCommands.Load(cmd); ok {
		return existing.(*clapCommand)
	}
	created, _ := clapCommands.LoadOrStore(cmd, &clapCommand{cmd: cmd})
	return created.(*clapCommand)
}

// subcommand adds child as clap adds a subcommand: it takes the parent's
// next display order.
func (c *clapCommand) subcommand(child *cobra.Command) {
	c.nextOrder++
	c.cmd.AddCommand(child)
}

// find is the argument with id, declared here or inherited.
func (c *clapCommand) find(id string) *clapArg {
	for _, arg := range c.allArgs() {
		if arg.id == id {
			return arg
		}
	}
	return nil
}

// allArgs is the command's own arguments and the global ones of its
// ancestors, the ones a closer command declares first.
func (c *clapCommand) allArgs() []*clapArg {
	args := slices.Clone(c.args)
	for parent := c.cmd.Parent(); parent != nil; parent = parent.Parent() {
		for _, arg := range clapOf(parent).args {
			if arg.global {
				args = append(args, arg)
			}
		}
	}
	return args
}

// flatten declares the arguments of an argument struct flattened into the
// command (`#[command(flatten)]`), whose clap id is the struct's name.
func (c *clapCommand) flatten(id string, declare func()) {
	c.flattened = append(c.flattened, clapGroup{id: id, multiple: true})
	c.flattening = id
	declare()
	c.flattening = ""
}

// allGroups is the command's groups in the order clap's derive adds them:
// the group of the command's own argument struct, those of the structs
// flattened into it, then the declared ones. The struct groups take any
// number of members and matter only where clap names a group in a usage
// line.
func (c *clapCommand) allGroups() []clapGroup {
	var groups []clapGroup
	if len(c.flattened) == 0 {
		own := clapGroup{id: "\x00args", multiple: true}
		for _, arg := range c.args {
			own.args = append(own.args, arg.id)
		}
		groups = append(groups, own)
	}
	groups = append(groups, c.flattened...)
	return append(groups, c.groups...)
}

// argOption configures one argument.
type argOption func(*clapArg)

func withShort(short string) argOption    { return func(a *clapArg) { a.short = short } }
func withLong(long string) argOption      { return func(a *clapArg) { a.long = long } }
func multiple() argOption                 { return func(a *clapArg) { a.multiple = true } }
func withValueName(name string) argOption { return func(a *clapArg) { a.valueName = name } }
func withEnv(name string) argOption       { return func(a *clapArg) { a.env = name } }
func withID(id string) argOption          { return func(a *clapArg) { a.id = id } }
func required() argOption                 { return func(a *clapArg) { a.required = true } }
func hidden() argOption                   { return func(a *clapArg) { a.hidden = true } }
func global() argOption                   { return func(a *clapArg) { a.global = true } }
func possibleValues(values ...string) argOption {
	return func(a *clapArg) { a.possible = values }
}

// valueEnum is a clap ValueEnum: each variant's value and its help.
func valueEnum(variants ...[2]string) argOption {
	return func(a *clapArg) {
		a.possible, a.possibleHelp = nil, nil
		for _, variant := range variants {
			a.possible = append(a.possible, variant[0])
			a.possibleHelp = append(a.possibleHelp, variant[1])
		}
	}
}

// visibleAlias is another long name the help lists (`visible_alias`).
func visibleAlias(long string) argOption {
	return func(a *clapArg) { a.aliases = append(a.aliases, long) }
}
func conflictsWith(ids ...string) argOption {
	return func(a *clapArg) { a.conflicts = append(a.conflicts, ids...) }
}
func requires(ids ...string) argOption {
	return func(a *clapArg) { a.requires = append(a.requires, ids...) }
}
func requiredUnlessPresent(ids ...string) argOption {
	return func(a *clapArg) { a.requiredUnlessPresent = append(a.requiredUnlessPresent, ids...) }
}
func requiredIfEq(id, value string) argOption {
	return func(a *clapArg) { a.requiredIfEq = append(a.requiredIfEq, [2]string{id, value}) }
}
func defaultValue(value string) argOption {
	return func(a *clapArg) { a.defaultValue = &value }
}

// valueDelimiter is clap's `value_delimiter`: each value given is split
// into several.
func valueDelimiter(delimiter string) argOption {
	return func(a *clapArg) { a.delimiter = delimiter }
}

// pathValue marks a PathBuf argument, whose value parser refuses an empty
// value.
func pathValue() argOption { return func(a *clapArg) { a.refusesEmpty = true } }

// allowHyphenValues is `allow_hyphen_values = true`: a word that looks like
// an option is the argument's value.
func allowHyphenValues() argOption { return func(a *clapArg) { a.allowHyphenValues = true } }

// trailingHyphenValues is `trailing_var_arg = true, allow_hyphen_values =
// true`: from the positional's first word on, every word is its value.
func trailingHyphenValues() argOption {
	return func(a *clapArg) { a.trailingVarArg, a.allowHyphenValues = true, true }
}

// longName is clap's default long name for a field: its id in kebab case.
func longName(id string) string { return strings.ReplaceAll(id, "_", "-") }

// valueNameOf is clap's default placeholder for a field: its id upper-cased.
func valueNameOf(id string) string { return strings.ToUpper(id) }

func (c *clapCommand) declare(arg *clapArg, options []argOption) *clapArg {
	for _, option := range options {
		option(arg)
	}
	if !arg.positional() {
		arg.order = c.nextOrder
		c.nextOrder++
	}
	c.args = append(c.args, arg)
	if c.flattening != "" {
		group := &c.flattened[len(c.flattened)-1]
		group.args = append(group.args, arg.id)
	}
	return arg
}

// option declares an option that takes a value. parse checks and stores
// each value given.
func (c *clapCommand) option(id string, help string, parse func(string) error, options ...argOption) *clapArg {
	return c.declare(&clapArg{id: id, long: longName(id), valueName: valueNameOf(id), help: help, parse: parse}, options)
}

// flag declares an option that takes no value.
func (c *clapCommand) flag(target *bool, id, help string, options ...argOption) *clapArg {
	return c.declare(&clapArg{id: id, long: longName(id), help: help, flagTarget: target}, options)
}

// positional declares the next positional argument.
func (c *clapCommand) positional(id, help string, parse func(string) error, options ...argOption) *clapArg {
	index := 1
	for _, arg := range c.args {
		if arg.positional() {
			index++
		}
	}
	return c.declare(&clapArg{id: id, index: index, valueName: valueNameOf(id), help: help, parse: parse}, options)
}

// group declares a clap ArgGroup.
func (c *clapCommand) group(id string, required, multiple bool, args ...string) {
	c.groups = append(c.groups, clapGroup{id: id, args: args, required: required, multiple: multiple})
}

// Value parsers for the field types the commands use.

func storeString(target *string) func(string) error {
	return func(raw string) error { *target = raw; return nil }
}

func storeOptional(target **string) func(string) error {
	return func(raw string) error { value := raw; *target = &value; return nil }
}

func appendString(target *[]string) func(string) error {
	return func(raw string) error { *target = append(*target, raw); return nil }
}

func storeU64(target **uint64, minimum uint64) func(string) error {
	return func(raw string) error {
		value, err := parseRustUint(raw, 64)
		if err != nil {
			return err
		}
		if value < minimum {
			return fmt.Errorf("%d is not in %d..%d", value, minimum, uint64(1<<64-1))
		}
		*target = &value
		return nil
	}
}

func storeUsize(target **int) func(string) error {
	return func(raw string) error {
		value, err := parseRustUint(raw, strconv.IntSize-1)
		if err != nil {
			return err
		}
		converted := int(value)
		*target = &converted
		return nil
	}
}

// parseRustUint parses an unsigned integer with the errors Rust's
// `str::parse` reports.
func parseRustUint(raw string, bits int) (uint64, error) {
	if raw == "" {
		return 0, errors.New("cannot parse integer from empty string")
	}
	digits := strings.TrimPrefix(raw, "+")
	if digits == "" {
		return 0, errors.New("invalid digit found in string")
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, errors.New("invalid digit found in string")
		}
	}
	value, err := strconv.ParseUint(digits, 10, bits)
	if err != nil {
		return 0, errors.New("number too large to fit in target type")
	}
	return value, nil
}

// parseRustInt parses a signed integer with the errors Rust's `str::parse`
// reports for an i64.
func parseRustInt(raw string) (int64, error) {
	if raw == "" {
		return 0, errors.New("cannot parse integer from empty string")
	}
	digits, negative := raw, false
	switch raw[0] {
	case '+':
		digits = raw[1:]
	case '-':
		digits, negative = raw[1:], true
	}
	if digits == "" {
		return 0, errors.New("invalid digit found in string")
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, errors.New("invalid digit found in string")
		}
	}
	if negative {
		digits = "-" + digits
	}
	value, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		if negative {
			return 0, errors.New("number too small to fit in target type")
		}
		return 0, errors.New("number too large to fit in target type")
	}
	return value, nil
}

// storeU32 is clap's `value_parser!(u32)`, a RangedI64ValueParser over
// 0..=u32::MAX; `.range(minimum..)` raises the start and keeps that end. The
// value parses as an i64 and must lie in the range.
func storeU32(target **uint32, minimum int64) func(string) error {
	return func(raw string) error {
		value, err := parseRustInt(raw)
		if err != nil {
			return err
		}
		if value < minimum || value > math.MaxUint32 {
			return fmt.Errorf("%d is not in %d..=%d", value, minimum, uint64(math.MaxUint32))
		}
		converted := uint32(value)
		*target = &converted
		return nil
	}
}

// longHelpExists is clap's long_help_exists: whether `--help` says more
// than `-h`. Of what makes a long help, mj's commands have only possible
// values with help; subcommands are not considered.
func (c *clapCommand) longHelpExists() bool {
	return slices.ContainsFunc(c.allArgs(), func(arg *clapArg) bool {
		return !arg.hidden && arg.showsPossibleValueHelp()
	})
}

// helpArgs are `-h, --help` and, on the root, `-V, --version`. useLong
// chooses the help flag's long help.
func helpArgs(cmd *cobra.Command, useLong bool) []*clapArg {
	help := "Print help"
	if clapOf(cmd).longHelpExists() {
		help = "Print help (see more with '--help')"
		if useLong {
			help = "Print help (see a summary with '-h')"
		}
	}
	args := []*clapArg{{id: "help", long: "help", short: "h", help: help, order: clapLastOrder}}
	if cmd.Version != "" {
		args = append(args, &clapArg{id: "version", long: "version", short: "V", help: "Print version", order: clapLastOrder})
	}
	return args
}

// commandPath is how clap names a command in usage lines: "mj sessions".
func commandPath(cmd *cobra.Command) string { return cmd.CommandPath() }

func visibleSubcommands(cmd *cobra.Command) []*cobra.Command {
	var visible []*cobra.Command
	for _, sub := range cmd.Commands() {
		if !sub.Hidden && sub.Name() != "completion" {
			visible = append(visible, sub)
		}
	}
	return visible
}

// usageLine is clap's help usage: the command, `[OPTIONS]` when there is
// an optional option, the required options, groups and positionals, and the
// subcommand placeholder.
func usageLine(cmd *cobra.Command) string { return parserOf(cmd).helpUsage() }

// displayWidth is the number of columns text takes, as clap counts it.
func displayWidth(text string) int { return utf8.RuneCountInString(text) }

// writeArgs is clap's write_args: one row per argument, sorted by display
// order, with the help beside the widest spec, or on the next line when one
// help would not fit beside it. The long help (useLong) puts every help on
// the next line with a blank line between arguments, lists possible values
// that have help one per line, and puts the environment variable, default,
// aliases and possible values in a paragraph of their own.
func writeArgs(b *strings.Builder, args []*clapArg, useLong bool) {
	longest := 2
	for _, arg := range args {
		width := displayWidth(arg.display(arg.required))
		if !arg.positional() {
			width = displayWidth(arg.spec())
		}
		longest = max(longest, width)
	}
	slices.SortStableFunc(args, func(a, b *clapArg) int {
		aOrder, aKey := a.sortKey()
		bOrder, bKey := b.sortKey()
		if order := cmp.Compare(aOrder, bOrder); order != 0 {
			return order
		}
		return cmp.Compare(aKey, bKey)
	})
	nextLine := useLong
	for _, arg := range args {
		taken := longest + 4
		helpWidth := displayWidth(arg.help) + displayWidth(arg.specVals(false))
		if clapTermWidth >= taken && float32(taken)/float32(clapTermWidth) > 0.40 && helpWidth > clapTermWidth-taken {
			nextLine = true
		}
	}
	for i, arg := range args {
		if i != 0 {
			b.WriteString("\n")
			if nextLine && useLong {
				b.WriteString("\n")
			}
		}
		spec := arg.spec()
		b.WriteString("  " + spec)
		spaces := longest + 4
		if nextLine {
			b.WriteString("\n          ")
			spaces = 10
		} else {
			b.WriteString(strings.Repeat(" ", longest+2-displayWidth(spec)))
		}
		// clap indents every line of the help after the first, blank ones
		// included, to where the first starts.
		indent := func(text string, spaces int) string {
			return strings.ReplaceAll(text, "\n", "\n"+strings.Repeat(" ", spaces))
		}
		help := arg.help
		vals := arg.specVals(useLong)
		if vals != "" && !useLong {
			if help != "" {
				help += " "
			}
			help += vals
		}
		b.WriteString(indent(help, spaces))
		listedValues := arg.longPossibleValues(useLong)
		if listedValues {
			// "- " hangs in the help's indent.
			longestValue := 0
			for _, value := range arg.possible {
				longestValue = max(longestValue, displayWidth(value))
			}
			if help != "" {
				b.WriteString("\n\n" + strings.Repeat(" ", spaces))
			}
			b.WriteString("Possible values:")
			for index, value := range arg.possible {
				description := value
				if arg.possibleHelp[index] != "" {
					description += ": " + strings.Repeat(" ", longestValue-displayWidth(value)) + arg.possibleHelp[index]
				}
				b.WriteString("\n" + strings.Repeat(" ", spaces) + "- " + indent(description, spaces+2))
			}
		}
		if vals != "" && useLong {
			if help != "" || listedValues {
				vals = "\n\n" + vals
			}
			b.WriteString(indent(vals, spaces))
		}
	}
}

// writeHelp writes cmd's help as clap's default template lays it out.
// useLong asks for the long help (`--help`, `mj help <command>`), which a
// command has only when longHelpExists; otherwise both are the short help.
func writeHelp(out io.Writer, cmd *cobra.Command, useLong bool) {
	useLong = useLong && clapOf(cmd).longHelpExists()
	var b strings.Builder
	if cmd.Short != "" {
		b.WriteString(cmd.Short + "\n\n")
	}
	b.WriteString(usageLine(cmd))

	var sections []string
	if subs := visibleSubcommands(cmd); subs != nil {
		var section strings.Builder
		section.WriteString("Commands:\n")
		width := len("help")
		for _, sub := range subs {
			width = max(width, displayWidth(sub.Name()))
		}
		for _, sub := range subs {
			about := sub.Short
			// A cobra alias is a clap `visible_alias`: help lists it.
			if len(sub.Aliases) > 0 {
				about += " [aliases: " + strings.Join(sub.Aliases, ", ") + "]"
			}
			fmt.Fprintf(&section, "  %s%s  %s\n", sub.Name(), strings.Repeat(" ", width-displayWidth(sub.Name())), about)
		}
		fmt.Fprintf(&section, "  %-*s  %s", width, "help", "Print this message or the help of the given subcommand(s)")
		sections = append(sections, section.String())
	}
	var positionals, options []*clapArg
	for _, arg := range clapOf(cmd).allArgs() {
		switch {
		case arg.hidden:
		case arg.positional():
			positionals = append(positionals, arg)
		default:
			options = append(options, arg)
		}
	}
	if len(positionals) > 0 {
		var section strings.Builder
		section.WriteString("Arguments:\n")
		writeArgs(&section, positionals, useLong)
		sections = append(sections, section.String())
	}
	var section strings.Builder
	section.WriteString("Options:\n")
	writeArgs(&section, append(options, helpArgs(cmd, useLong)...), useLong)
	sections = append(sections, section.String())

	b.WriteString("\n\n" + strings.Join(sections, "\n\n"))
	io.WriteString(out, strings.TrimRight(b.String(), " \t\n")+"\n")
}

// reportError prints err the way the Rust mj does and returns the exit code.
// A usage error prints as clap's RichFormatter lays it out: the message, the
// tips, the usage line of the arguments given, and where to read more.
func reportError(stderr io.Writer, err error) int {
	var usage *UsageError
	if errors.As(err, &usage) {
		var b strings.Builder
		b.WriteString("error: " + usage.Message)
		suggested := len(usage.similar) > 0
		if suggested {
			quoted := make([]string, len(usage.similar))
			for index, similar := range usage.similar {
				quoted[index] = "'" + similar + "'"
			}
			if len(quoted) == 1 {
				fmt.Fprintf(&b, "\n\n  tip: a similar %s exists: %s", usage.similarKind, quoted[0])
			} else {
				fmt.Fprintf(&b, "\n\n  tip: some similar %ss exist: %s", usage.similarKind, strings.Join(quoted, ", "))
			}
		}
		if len(usage.tips) > 0 && !suggested {
			b.WriteString("\n")
		}
		for _, tip := range usage.tips {
			b.WriteString("\n  tip: " + tip)
		}
		if usage.usage != "" {
			b.WriteString("\n\n" + usage.usage)
		}
		if usage.noHint {
			b.WriteString("\n")
		} else {
			b.WriteString("\n\nFor more information, try '--help'.\n")
		}
		_, _ = io.WriteString(stderr, b.String())
		return 2
	}
	var help *helpRequested
	if errors.As(err, &help) {
		// A missing subcommand prints the short help.
		writeHelp(stderr, help.command, false)
		return 2
	}
	var exit *exitStatus
	if errors.As(err, &exit) {
		return exit.code
	}
	_, _ = io.WriteString(stderr, core.MainErrorReport(err))
	return 1
}

// exitStatus ends the process with code after the command has said what it
// had to (Rust's std::process::exit).
type exitStatus struct{ code int }

func (e *exitStatus) Error() string { return fmt.Sprintf("exit status %d", e.code) }
