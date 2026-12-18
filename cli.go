package main

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/alecthomas/kong"
	clib "github.com/gechr/clib/cli/kong"
	"github.com/gechr/clib/help"
	"github.com/gechr/clib/theme"
	"github.com/gechr/clog"
	"github.com/gechr/conductor"
	cli "github.com/gechr/conductor/cli/kong"
	"github.com/gechr/forge"
	"github.com/gechr/x/ansi"
	"github.com/gechr/x/human"
	xslices "github.com/gechr/x/slices"
	xstrings "github.com/gechr/x/strings"
)

const (
	defaultParallelism = 20
	keywordAll         = "all"
	methodSSH          = forge.SchemeSSH
	methodHTTPS        = forge.SchemeHTTPS
	nameGit            = "git"
	nameJJ             = "jj"
	vcsGit             = nameGit
	vcsJJ              = nameJJ

	mirrorDocsURL = "https://docs.github.com/en/repositories/creating-and-managing-repositories/duplicating-a-repository"
)

type ageFilter struct {
	raw string
	op  string
	age time.Duration
}

func (f *ageFilter) UnmarshalText(text []byte) error {
	raw := strings.TrimSpace(string(text))
	value := strings.TrimLeft(raw, "<>=")
	op := strings.TrimSuffix(raw, value)
	switch op {
	case "":
		op = "<="
	case "<", "<=", ">", ">=":
	default:
		return fmt.Errorf("invalid duration comparison %q", op)
	}
	d, err := human.ParseDuration(strings.TrimSpace(value))
	if err != nil {
		return err
	}
	if d <= 0 {
		return fmt.Errorf("duration must be positive")
	}
	*f = ageFilter{raw: raw, op: op, age: d}
	return nil
}

func (f ageFilter) matches(now, timestamp time.Time) bool {
	if f.raw == "" {
		return true
	}
	if timestamp.IsZero() {
		return false
	}
	age := now.Sub(timestamp)
	switch f.op {
	case "<":
		return age < f.age
	case "<=":
		return age <= f.age
	case ">":
		return age > f.age
	case ">=":
		return age >= f.age
	}
	return false
}

type CLI struct {
	clib.CompletionFlags
	cli.SelfUpdateFlag

	Repos []string `name:"repo" help:"Repositories to clone." arg:"" optional:""`

	Owner string `help:"GitHub owner/organization" short:"O" aliases:"org,organization" placeholder:"<owner>" clib:"terse='Owner/org',group='Filters/1'" env:"CLONE_OWNER"`

	Archived   bool      `help:"Include archived repositories"    aliases:"archive,archives" clib:"terse='Include archived',group='Filters/2'"`
	Forked     bool      `help:"Include forked repositories"      aliases:"fork,forks"       clib:"terse='Include forked',group='Filters/2'"`
	Languages  []string  `help:"Filter by language (repeatable)"                             clib:"terse='Language',group='Filters/2'"         name:"language" short:"l" placeholder:"<lang>"`
	Topics     []string  `help:"Filter by topic (repeatable)"                                clib:"terse='Topic',group='Filters/2'"            name:"topic"    short:"t" placeholder:"<topic>"`
	Pushed     ageFilter `help:"Filter by time since last push"                              clib:"terse='Last push',group='Filters/2'"                                  placeholder:"<duration>"`
	Updated    ageFilter `help:"Filter by time since last update"                            clib:"terse='Last update',group='Filters/2'"                                placeholder:"<duration>"`
	Stars      string    `help:"Filter by star count"                                        clib:"terse='Stars',group='Filters/2'"                                      placeholder:"<expr>"`
	Visibility string    `help:"Filter by visibility"             aliases:"viz"              clib:"terse='Visibility',group='Filters/2'"                                 placeholder:"<viz>"      default:"all" enum:"all,public,private,internal"`

	Starred  bool `help:"Clone repositories starred by the user" clib:"terse='Starred',group='Filters/3'"`
	Watching bool `help:"Clone repositories watched by the user" clib:"terse='Watching',group='Filters/3'"`

	IncludePatterns []string `name:"include-pattern" help:"Only clone repositories matching regex (repeatable)" short:"i" placeholder:"<regex>" clib:"hide-long,terse='Include (regex)',group='Filters/4'"`
	Includes        []string `name:"include"         help:"Only clone repositories by exact name (repeatable)"            placeholder:"<name>"  clib:"no-indent,terse='Include',group='Filters/4'"`

	ExcludePatterns []string `name:"exclude-pattern" help:"Skip repositories matching regex (repeatable)" short:"e" placeholder:"<regex>" clib:"hide-long,terse='Exclude (regex)',group='Filters/5'"`
	Excludes        []string `name:"exclude"         help:"Skip repositories by exact name (repeatable)"            placeholder:"<name>"  clib:"no-indent,terse='Exclude',group='Filters/5'"`

	Branch      string `help:"Clone a specific branch"                                    short:"b" aliases:"bookmark" placeholder:"<name>"   clib:"terse='Branch',group='Options/1'"`
	Depth       int    `help:"Create a shallow clone of the given depth"                                               placeholder:"<n>"      clib:"terse='Depth',group='Options/1'"                         xor:"shallow"`
	Filter      string `help:"Partial clone filter (git only)"                                                         placeholder:"<spec>"   clib:"terse='Partial clone filter',group='Options/1'"`
	Quick       bool   "help:\"Shallow single-branch clone (alias for `--depth=1 --single-branch`)\" short:\"Q\"                                         clib:\"terse='Quick clone',group='Options/1'\"                 xor:\"shallow\""
	Recursive   bool   "help:\"Clone submodules recursively (shallow with `--quick`)\"                                         aliases:\"recurse-submodules\"                        clib:\"terse='Recursive',group='Options/1'\""
	Sparse      bool   `help:"Check out only top-level files (git only)"                                                                      clib:"terse='Sparse checkout',group='Options/1'"`
	SkipLFS     bool   `help:"Skip downloading Git LFS objects (leaves pointer files)"    short:"L"                                           clib:"terse='Skip LFS',group='Options/1'"                                                     name:"skip-lfs"`
	Method      string `help:"Clone method"                                               short:"m"                    placeholder:"<method>" clib:"terse='Clone method',enum='ssh,https',group='Options/1'"                                                default:"ssh" enum:"ssh,https,http" env:"CLONE_METHOD"`
	Mirror      bool   `help:"Create a mirror clone"                                                                                          clib:"terse='Mirror clone',group='Options/1'"                  xor:"fetch-mirror"`
	Forge       string `help:"Forge to use for bare owner/repo arguments"                                              placeholder:"<forge>"  clib:"terse='Forge',group='Options/2'"`
	VCS         string `help:"Version control system"                                                                  placeholder:"<vcs>"    clib:"terse='VCS',enum='git,jj',group='Options/2'"                                                            default:"git" enum:"git,jj"`
	JJ          bool   "help:\"Clone with `jj` (alias for `--vcs=jj`)\"                                                                                  clib:\"terse='Jujutsu',group='Options/2'\"                                                                                        xor:\"vcs\""
	Git         bool   "help:\"Clone with `git` (alias for `--vcs=git`)\"                                                                                clib:\"terse='Git',group='Options/2'\"                                                                                            xor:\"vcs\""
	Directory   string `help:"Clone into a specific directory"                            short:"d" aliases:"dir"      placeholder:"<path>"   clib:"terse='Directory',group='Options/3'"                     xor:"location"                                                                                           type:"path"`
	OwnerDir    bool   `help:"Clone into a subdirectory named after the repository owner" short:"D"                                           clib:"terse='Owner subdirectory',group='Options/3'"                                                                                               env:"CLONE_OWNER_DIR"`
	Temp        bool   `help:"Clone into a temporary directory"                           short:"T"                                           clib:"terse='Temporary directory',group='Options/3'"           xor:"location"`
	Print       bool   "help:\"Print temp directory path to stdout (requires `--temp`; implies `--quiet`)\"                                              clib:\"terse='Print temp path',group='Options/3'\""
	Fetch       bool   `help:"Fetch updates for existing clones instead of skipping"                                                          clib:"terse='Fetch existing',group='Options/4'"                xor:"fetch-force,fetch-mirror"`
	Pull        bool   `help:"Pull updates for existing clones"                                                                               clib:"terse='Pull existing',group='Options/4'"`
	Force       bool   `help:"Overwrite existing clones"                                  short:"f"                                           clib:"terse='Force overwrite',group='Options/4'"               xor:"fetch-force"`
	Parallelism int    `help:"Number of parallel clones"                                  short:"P"                    placeholder:"<n>"      clib:"terse='Parallelism',group='Options/4'"                                                                  default:"20"`
	Quiet       bool   `help:"Suppress informational output"                              short:"q"                                           clib:"terse='Quiet',group='Miscellaneous/2'"                   xor:"verbosity"`
	Verbose     bool   `help:"Show additional progress information"                       short:"v"                                           clib:"terse='Verbose',group='Miscellaneous/2'"                 xor:"verbosity"`
	Debug       bool   `help:"Show debug logs"                                                                                                clib:"terse='Debug logs',group='Miscellaneous/2'"              xor:"verbosity"`

	DryRun bool `help:"Show what would be cloned without cloning" short:"n" aliases:"dry" clib:"terse='Dry run',group='Options/5'"`

	Color   clog.ColorMode `help:"When to use color" aliases:"colour" clib:"terse='Color mode',group='Miscellaneous/1'" default:"auto" enum:"auto,always,never"`
	Version bool           `help:"Print version"                      clib:"terse='Version',group='Miscellaneous/3'"                                            short:"V"`

	Height float64 `help:"Maximum height as a percentage of the terminal (0.0-1.0)." hidden:"" default:"0.5"`

	binGit      string `kong:"-"`
	binJJ       string `kong:"-"`
	explicitVCS bool   `kong:"-"`
	doneStatus  string `kong:"-"`

	forge       forge.Forge `kong:"-"`
	StarsFilter rangeFilter `kong:"-"`

	LanguageFilters [][]string `kong:"-"`
	TopicFilters    [][]string `kong:"-"`
}

// ConductorFlags implements [conductor.FlagSource]. Clone's --verbose and
// --quiet steer its own progress output, not clog; only --debug maps to clog
// verbosity.
func (c *CLI) ConductorFlags() conductor.Flags {
	return conductor.Flags{Verbose: c.Debug, Color: c.Color}
}

// afterParse applies the post-parse validation and env fallbacks that kong
// cannot express: the --vcs/--git/--jj exclusivity and the CLONE_VCS default.
func (c *CLI) afterParse(kctx *kong.Context) error {
	explicitVCS, explicitAlias := explicitVCSFlags(kctx)
	if explicitVCS && explicitAlias != "" {
		return &userError{
			msg:      fmt.Sprintf("--%s and --vcs can't be used together", explicitAlias),
			exitCode: exitCodeUsage,
		}
	}
	if explicitVCS || explicitAlias != "" {
		c.explicitVCS = true
		return nil
	}

	v := envLower(envCloneVCS)
	if v == "" {
		return nil
	}
	c.VCS = v
	if err := c.Validate(); err != nil {
		return &userError{msg: err.Error(), exitCode: exitCodeUsage}
	}
	return nil
}

func vcsDefault() string {
	if v := envLower(envCloneVCS); v != "" {
		return v
	}
	return vcsGit
}

// methodForToken picks the default clone method when the user has set neither
// --method nor CLONE_METHOD. SSH suits a configured account, but it fails on a
// machine with no SSH key - which strongly correlates with having no token
// either - so anonymous use defaults to HTTPS, which clones public
// repositories without any credentials.
func methodForToken(hasToken bool) string {
	if hasToken {
		return methodSSH
	}
	return methodHTTPS
}

func (c *CLI) Normalize() {
	if c.Method == "http" {
		c.Method = methodHTTPS
	}
	switch {
	case c.Git:
		c.VCS = vcsGit
	case c.JJ:
		c.VCS = vcsJJ
	case c.VCS == "":
		c.VCS = vcsGit
	}
	c.Languages = xslices.UniqueFold(c.Languages)
	if c.Quick && c.Depth == 0 {
		c.Depth = 1
	}
	if c.Print {
		c.Quiet = true
	}
	if c.Forge == "" {
		c.Forge = envLower(envCloneForge)
	}
}

func (c *CLI) hasRepoSelector() bool {
	switch {
	case len(c.Repos) > 0,
		len(c.Languages) > 0,
		len(c.Topics) > 0,
		c.Pushed.raw != "",
		c.Updated.raw != "",
		c.StarsFilter.present(),
		c.Starred,
		c.Watching,
		c.Owner != "",
		c.Visibility != keywordAll:
		return true
	}
	return false
}

func (c *CLI) validateStarsFilter() error {
	if c.Stars == "" {
		return nil
	}
	r, err := parseRangeFilter(c.Stars)
	if err != nil {
		return fmt.Errorf("--stars: %w", err)
	}
	c.StarsFilter = r
	return nil
}

func (c *CLI) Validate() error {
	if c.Version {
		return nil
	}
	c.Normalize()
	if c.VCS != vcsGit && c.VCS != vcsJJ {
		return fmt.Errorf("--vcs must be one of: git, jj (got %q)", c.VCS)
	}
	languageGroups, err := parseFilters("language", c.Languages)
	if err != nil {
		return err
	}
	var langs []string
	for _, group := range languageGroups {
		langs = append(langs, group...)
	}
	c.Languages = xslices.UniqueFold(langs)
	if len(c.Languages) > 0 {
		c.LanguageFilters = [][]string{c.Languages}
	}
	topicFilters, err := parseFilters("topic", c.Topics)
	if err != nil {
		return err
	}
	c.TopicFilters = uniqueTopicFilters(topicFilters)
	if starsErr := c.validateStarsFilter(); starsErr != nil {
		return starsErr
	}
	if !c.hasRepoSelector() {
		return fmt.Errorf("at least one repository is required")
	}
	if c.Print && !c.Temp {
		return fmt.Errorf("--print requires --temp")
	}
	if c.Parallelism < 1 {
		return fmt.Errorf("--parallelism must be at least 1")
	}
	if c.Depth < 0 {
		return fmt.Errorf("--depth must be non-negative")
	}
	if c.Filter != "" && c.VCS == vcsJJ {
		return fmt.Errorf("--filter is not supported with jj (use --git)")
	}
	if c.Mirror && c.VCS == vcsJJ {
		return fmt.Errorf("--mirror is not supported with jj (use --vcs=git)")
	}
	if c.Sparse && c.VCS == vcsJJ {
		return fmt.Errorf("--sparse is not supported with jj (use --git)")
	}
	if c.Recursive && c.Mirror {
		return fmt.Errorf("--recursive and --mirror can't be used together")
	}
	if c.Sparse && c.Mirror {
		return fmt.Errorf("--sparse and --mirror can't be used together")
	}
	if c.Pull && c.Mirror {
		return fmt.Errorf("--pull and --mirror can't be used together")
	}
	resolved, err := forge.Resolve(c.Forge)
	if err != nil {
		return err
	}
	c.forge = resolved
	return c.validateForgeFlags()
}

func (c *CLI) validateForgeFlags() error {
	if c.forge.Host == forge.HostGitHub {
		return nil
	}
	var offending []string
	if c.Archived {
		offending = append(offending, "--archived")
	}
	if c.Forked {
		offending = append(offending, "--forked")
	}
	if len(c.Languages) > 0 {
		offending = append(offending, "--language")
	}
	if len(c.Topics) > 0 {
		offending = append(offending, "--topic")
	}
	if c.Pushed.raw != "" {
		offending = append(offending, "--pushed")
	}
	if c.Updated.raw != "" {
		offending = append(offending, "--updated")
	}
	if c.StarsFilter.present() {
		offending = append(offending, "--stars")
	}
	if c.Starred {
		offending = append(offending, "--starred")
	}
	if c.Watching {
		offending = append(offending, "--watching")
	}
	if c.Visibility != "" && c.Visibility != keywordAll {
		offending = append(offending, "--visibility")
	}
	if len(offending) == 0 {
		return nil
	}
	return fmt.Errorf(
		"%s is only currently supported for GitHub hosts",
		strings.Join(offending, "/"),
	)
}

func parseFilters(key string, values []string) ([][]string, error) {
	var filters [][]string
	for _, value := range values {
		if xstrings.IsBlank(value) {
			return nil, fmt.Errorf("invalid %s filter %q", key, value)
		}
		for clause := range strings.SplitSeq(value, ",") {
			clause = strings.TrimSpace(clause)
			if clause == "" {
				return nil, fmt.Errorf("invalid %s filter %q", key, value)
			}

			var group []string
			for option := range strings.SplitSeq(clause, "/") {
				option = strings.TrimSpace(option)
				if option == "" {
					return nil, fmt.Errorf("invalid %s filter %q", key, value)
				}
				group = append(group, option)
			}
			filters = append(filters, group)
		}
	}
	return filters, nil
}

func uniqueTopicFilters(filters [][]string) [][]string {
	folded := xslices.Map(filters, xslices.UniqueFold)
	return xslices.UniqueFunc(folded, func(group []string) string {
		keyParts := xslices.Map(group, func(option string) string {
			return strings.ToLower(strings.TrimSpace(option))
		})
		slices.SortFunc(keyParts, xstrings.CompareNatural)
		return strings.Join(keyParts, "\x00")
	})
}

// setMethodDefault overrides the --method flag's parse default with the
// auth-aware choice. See methodForToken.
func setMethodDefault(parser *kong.Kong) {
	method := methodForToken(githubToken() != "")
	for _, flag := range parser.Model.Flags {
		if flag.Name == "method" {
			flag.Default = method
			return
		}
	}
}

func explicitVCSFlags(ctx *kong.Context) (bool, string) {
	var explicitVCS bool
	var explicitAlias string
	for _, path := range ctx.Path {
		if path.Flag == nil || path.Resolved {
			continue
		}
		switch path.Flag.Name {
		case "vcs":
			explicitVCS = true
		case "git", "jj":
			explicitAlias = path.Flag.Name
		}
	}
	return explicitVCS, explicitAlias
}

func cloneHelpSections(th *theme.Theme) func(*kong.Context) ([]help.Section, error) {
	return func(ctx *kong.Context) ([]help.Section, error) {
		sections, err := clib.NodeSections(ctx, clib.WithArguments(&CLI{}))
		if err != nil {
			return nil, err
		}
		replaceHelpSectionContent(sections, "Usage", styledUsageText(th))
		replaceHelpSectionContent(sections, "Arguments", styledArgumentsText(th))

		patchHelpFlag(sections, "mirror", func(flag *help.Flag) {
			flag.Desc = fmt.Sprintf(
				"Create a %s clone (git only)",
				ansi.Auto().Hyperlink(mirrorDocsURL, "mirror"),
			)
		})
		patchHelpFlag(sections, "vcs", func(flag *help.Flag) {
			flag.EnumDefault = vcsDefault()
		})
		patchHelpFlag(sections, "method", func(flag *help.Flag) {
			flag.EnumDefault = methodForToken(githubToken() != "")
		})

		return sections, nil
	}
}

func cloneHelpOrdering() help.Option {
	return help.OptionFunc(func(sections []help.Section) []help.Section {
		for i := range sections {
			if sections[i].Title != "Miscellaneous" {
				continue
			}

			var (
				otherGroups  []help.Content
				helpGroup    help.Content
				versionGroup help.Content
			)
			for _, content := range sections[i].Content {
				flagGroup, ok := content.(help.FlagGroup)
				if !ok {
					otherGroups = append(otherGroups, content)
					continue
				}

				switch {
				case flagGroupHasLong(flagGroup, "version"):
					versionGroup = content
				case flagGroupHasLong(flagGroup, "help") || flagGroupHasShort(flagGroup, "h"):
					helpGroup = content
				default:
					otherGroups = append(otherGroups, content)
				}
			}

			if versionGroup != nil {
				otherGroups = append(otherGroups, versionGroup)
			}
			if helpGroup != nil {
				otherGroups = append(otherGroups, helpGroup)
			}

			sections[i].Content = otherGroups
			break
		}
		return sections
	})
}

func replaceHelpSectionContent(sections []help.Section, title string, content help.Content) {
	for i := range sections {
		if sections[i].Title != title {
			continue
		}
		sections[i].Content = []help.Content{content}
		return
	}
}

func patchHelpFlag(sections []help.Section, long string, fn func(*help.Flag)) {
	for i := range sections {
		for j, content := range sections[i].Content {
			flagGroup, ok := content.(help.FlagGroup)
			if !ok {
				continue
			}

			changed := false
			for k := range flagGroup {
				if flagGroup[k].Long != long {
					continue
				}
				fn(&flagGroup[k])
				changed = true
			}
			if changed {
				sections[i].Content[j] = flagGroup
				return
			}
		}
	}
}

func flagGroupHasLong(flagGroup help.FlagGroup, long string) bool {
	for _, flag := range flagGroup {
		if flag.Long == long {
			return true
		}
	}
	return false
}

func flagGroupHasShort(flagGroup help.FlagGroup, short string) bool {
	for _, flag := range flagGroup {
		if flag.Short == short {
			return true
		}
	}
	return false
}

func styledUsageText(th *theme.Theme) help.Text {
	return help.Text(fmt.Sprintf(
		"%s %s %s",
		th.HelpCommand.Render("clone"),
		th.HelpFlag.Render("[options]"),
		th.HelpArg.Render("[<owner>/]<repo>[=<dir>]…"),
	))
}

func styledArgumentsText(th *theme.Theme) help.Text {
	return help.Text(fmt.Sprintf(
		`%s

  Repositories to clone (use %s to clone everything)

  If specified, %s takes precedence over the %s flag

  Use %s to override the local directory name`,
		th.HelpArg.Render("[<owner>/<repo>[=<dir>]]"),
		th.HelpArg.Render("all"),
		th.HelpArg.Render("<owner>"),
		th.HelpFlag.Render("--owner"),
		th.HelpArg.Render("=<dir>"),
	))
}

func buildExamplesSection() help.Section {
	return help.Section{
		Title: "Examples",
		Content: []help.Content{
			help.Examples{
				{
					Comment: "Clone a specific repository",
					Command: "clone owner/repo",
				},
				{
					Comment: "Clone multiple repositories",
					Command: "clone owner/repo-one owner/repo-two",
				},
				{
					Comment: "Clone all Go repositories",
					Command: "clone --language=Go",
				},
				{
					Comment: "Clone specific repos only if they match filter",
					Command: "clone repo-a repo-b --language=Go",
				},
				{
					Comment: "Clone repositories pushed within the last two weeks",
					Command: "clone --pushed=2w",
				},
				{
					Comment: "Clone repositories updated in the last day but last pushed over a year ago",
					Command: "clone --updated '<1d' --pushed '>1y'",
				},
				{
					Comment: "Clone repositories with 5 to 50 stars",
					Command: "clone --stars=5..50",
				},
				{
					Comment: "Keep history and fetch file contents on demand",
					Command: "clone --git --filter=blob:none owner/repo",
				},
				{
					Comment: "Quick shallow clone (no history, default branch only)",
					Command: "clone --quick owner/repo",
				},
				{
					Comment: "Clone a repository from a different owner",
					Command: "clone other-owner/repo",
				},
				{
					Comment: "Clone into a custom directory name",
					Command: "clone owner/repo=local-dir",
				},
				{
					Comment: "Clone all repositories from a different owner",
					Command: "clone -O other-owner all",
				},
				{
					Comment: "Clone into a specific directory",
					Command: "clone -d ~/projects/go --language=Go",
				},
				{
					Comment: "Preserve owner/repository directory structure",
					Command: "clone -D gechr/clone",
				},
				{
					Comment: "Clone a specific branch with shallow depth",
					Command: "clone --branch=main --depth=1 owner/repo",
				},
				{
					Comment: "Clone using HTTPS instead of SSH",
					Command: "clone --method=https owner/repo",
				},
				{
					Comment: "Clone from a GitHub URL",
					Command: "clone https://github.com/owner/repo",
				},
				{
					Comment: "Clone a pull request (checks out the PR branch)",
					Command: "clone https://github.com/owner/repo/pull/21",
				},
				{
					Comment: "Clone a PR using shorthand",
					Command: "clone owner/repo#21",
				},
				{
					Comment: "Clone from an SSH clone URL",
					Command: "clone git@github.com:owner/repo.git",
				},
				{
					Comment: "Fetch existing repos, clone new ones",
					Command: "clone --fetch --language=Go",
				},
			},
		},
	}
}
