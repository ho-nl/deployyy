package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/huh/v2"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// A project as GET /v10/projects of the Vercel API lists it.
type vercelProject struct {
	ID, Name                                                                             string
	Framework, BuildCommand, InstallCommand, OutputDirectory, RootDirectory, NodeVersion string
	CommandForIgnoringBuildStep                                                          string
	SSOProtection, PasswordProtection                                                    any
	Link                                                                                 *struct{ Type, Org, Repo, ProductionBranch string }
	Targets                                                                              struct {
		Production *struct {
			ID   string
			Meta struct{ GithubCommitRef string }
		}
	}
}

// root is the root directory without a slash at its ends. Empty for the root of the repository.
func (project vercelProject) root() string {
	return strings.Trim(strings.TrimPrefix(project.RootDirectory, "./"), "/")
}

// A variable of a project (/v10/projects/{id}/env), or a variable that several projects of a team share (/v1/env).
type vercelVariable struct {
	ID, Key, Type, Visibility, Value, GitBranch, Comment string
	Target                                               vercelTargets
	CustomEnvironmentIDs                                 []string
	Decrypted                                            bool
	ContentHint                                          *struct{ Type string }
	EdgeConfigID                                         string
}

// The API answers one target as a string.
type vercelTargets []string

func (targets *vercelTargets) UnmarshalJSON(body []byte) error {
	var one string
	if json.Unmarshal(body, &one) == nil {
		*targets = vercelTargets{one}
		return nil
	}
	return json.Unmarshal(body, (*[]string)(targets))
}

// One value of the new app.
type importedVariable struct {
	vercelVariable
	// The address of the readable value at the Vercel API. Empty for a Secret, which Vercel never returns.
	address string
	levels  []string
}

// A domain of an environment, or a redirect to another domain of the same environment.
type importedDomain struct{ host, redirectTo string }

// A lasting environment: the branch of production, a branch with a domain of its own, or the branch of a custom environment.
type importedEnvironment struct {
	branch string
	// The product and its release line in the code of the branch, such as GraphCommerce 10.
	application string
	domains     []importedDomain
}

// One app whose gateway entry can be linked during import.
type connectionOption struct {
	Name, Entry, DefaultBranch string
	Branches                   []string
	App                        struct {
		ID, Slug, DisplayName string
		Project               struct{ Slug, DisplayName string }
	}
}

func (opt connectionOption) label(sameProject bool) string {
	appName := cmp.Or(opt.App.DisplayName, opt.App.Slug, opt.Name)
	base := appName
	if !sameProject {
		if project := cmp.Or(opt.App.Project.DisplayName, opt.App.Project.Slug); project != "" {
			base = project + " / " + appName
		}
	}
	if opt.Entry != "" {
		return base + " / " + opt.Entry
	}
	return base
}

// One chosen gateway connection of the new app.
type importedConnection struct {
	appID, name, label, fallbackBranch string
}

// What the import makes of one Vercel project.
type vercelImport struct {
	project vercelProject
	// The environments of the app, production first.
	environments []*importedEnvironment
	// The slugs of the project and the app on Deployyy.
	projectSlug, slug string
	app               map[string]any
	// Gateway entries expected by the recipe and candidate apps in the team.
	connectionEntries []string
	connectionOptions []connectionOption
	connections       []importedConnection
	// The Node.js major version that production runs on Vercel.
	node      string
	variables []importedVariable
	// The variables without a readable value, one per level that needs a value.
	missing []importedVariable
	// What a person must know or do.
	notes []string
	// Why the import cannot create the app.
	refusal string
}

// The build output of a framework that Vercel serves as static files when the project names no output directory.
var staticOutputs = map[string]string{
	"create-react-app": "build", "docusaurus": "build", "docusaurus-2": "build", "eleventy": "_site", "gatsby": "public",
	"parcel": "dist", "preact": "build", "vite": "dist", "vue": "dist",
}

// The packages of a server that runs on Vercel only, and the change that the code needs.
var vercelPackages = map[string]string{
	"@astrojs/vercel":          "@astrojs/node",
	"@sveltejs/adapter-auto":   "@sveltejs/adapter-node",
	"@sveltejs/adapter-vercel": "@sveltejs/adapter-node",
	"@vercel/react-router":     "@react-router/node",
	"@vercel/remix":            "@remix-run/node",
}

var levelNames = map[string]string{"PRODUCTION": "production", "STAGING": "staging", "PREVIEW": "preview", "DEVELOPMENT": "development"}

var (
	staticExport    = regexp.MustCompile(`\boutput\s*:\s*['"\x60]export['"\x60]`)
	ownCacheHandler = regexp.MustCompile(`\bcacheHandlers?\s*:`)
	firstNumber     = regexp.MustCompile(`\d+`)
	githubRemote    = regexp.MustCompile(`(?m)github\.com[:/]([^/\s]+/[^/\s]+?)(?:\.git)?/?$`)
	notInSlug       = regexp.MustCompile(`[^a-z0-9]+`)
	dotEnvLine      = regexp.MustCompile(`(?m)^[ \t]*(?:export[ \t]+)?([A-Za-z_][\w.-]*)[ \t]*=[ \t]*("(?:\\[\s\S]|[^"\\])*"|'[^']*'|[^\r\n]*)`)
)

// vercelAPI reads one address of the Vercel API through the Vercel CLI, so the token of the person stays in that CLI.
func vercelAPI[Answer any](ctx context.Context, vercelTeam, address string) (Answer, error) {
	var answer Answer
	arguments := []string{"api", address, "--raw"}
	if vercelTeam != "" {
		arguments = append(arguments, "--scope", vercelTeam)
	}
	command := exec.CommandContext(ctx, "vercel", arguments...)
	var failure bytes.Buffer
	command.Stderr = &failure
	body, err := command.Output()
	var refused struct {
		Error   *struct{ Message string }
		Status  string
		Message string
	}
	_ = json.Unmarshal(body, &refused)
	switch {
	case refused.Error != nil:
		return answer, fmt.Errorf("Vercel refused %s: %s", address, refused.Error.Message)
	case refused.Status == "action_required":
		return answer, fmt.Errorf("Vercel refused %s: %s", address, refused.Message)
	case err != nil:
		return answer, fmt.Errorf("vercel api %s failed: %w\n%s", address, err, strings.TrimSpace(failure.String()))
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return answer, fmt.Errorf("vercel api %s answered without the expected JSON: %w", address, err)
	}
	return answer, nil
}

func slugOf(name string, limit int) string {
	slug := strings.Trim(notInSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	return strings.Trim(slug[:min(len(slug), max(limit, 0))], "-")
}

// readDotEnv returns the values of a .env file. A key without a value and the placeholder of vercel env pull for a Secret are no value.
func readDotEnv(file string) (map[string]string, error) {
	values := map[string]string{}
	if file == "" {
		return values, nil
	}
	if below, found := strings.CutPrefix(file, "~/"); found {
		if home, err := os.UserHomeDir(); err == nil {
			file = filepath.Join(home, below)
		}
	} else if below, found := strings.CutPrefix(file, `~\`); found {
		if home, err := os.UserHomeDir(); err == nil {
			file = filepath.Join(home, below)
		}
	}
	body, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	for _, match := range dotEnvLine.FindAllStringSubmatch(string(body), -1) {
		value := match[2]
		switch {
		case strings.HasPrefix(value, `"`) && len(value) > 1:
			value = strings.NewReplacer(`\n`, "\n", `\r`, "\r", `\"`, `"`, `\\`, `\`).Replace(value[1 : len(value)-1])
		case strings.HasPrefix(value, "'") && len(value) > 1:
			value = value[1 : len(value)-1]
		default:
			value, _, _ = strings.Cut(value, " #")
			value = strings.TrimSpace(value)
		}
		if value != "" && value != "[SENSITIVE]" {
			values[match[1]] = value
		}
	}
	return values, nil
}

func importCommand() *cobra.Command {
	parent := &cobra.Command{Use: "import", Short: "Import projects of another host", Long: "Imports projects of another host as apps."}
	var vercelTeam, team, projectSlug, productionFile, previewFile string
	var branchFiles map[string]string
	var create bool
	vercel := &cobra.Command{
		Use:   "vercel [<vercel project>...]",
		Short: "Import Vercel projects",
		Long: `In a terminal, the command asks for the Vercel team, the Deployyy team, the Vercel projects, a new or existing Deployyy project and each missing value. Then the command prints what each new app gets and what stays at Vercel, and creates the apps after a confirmation. A flag or a project name answers its question. In a Git repository, the list of projects starts with the projects of that repository.

Without a terminal, such as in a script or a pipe, the command prints that report and creates nothing. Without a project name, the report lists each project of the Vercel team. The report reads no value of a variable.

--create asks no question and creates one app for each named project. With --create, an import with a refusal or a missing value creates nothing.

  repository      A GitHub repository. The Deployyy GitHub App needs access to the repository.
  project, app    In a terminal, a person picks a new or existing project. Else the project has the name of the repository, or --project. The app has the name of the Vercel project. Vercel projects of one repository become apps of one project. An app that exists stays as it is.
  production      The branch of the live site on Vercel. When that branch is gone or lacks the root directory: the production branch of the settings, else the default branch on GitHub.
  staging         Each branch with a domain of its own, and each custom environment of one branch.
  previews        Each open pull request.
  build           The install command, the build command, the root directory, the output directory and the Node.js version that production runs on Vercel.
  variables       Production values reach production. Preview values reach staging and previews. Development values reach development. A value of a Git branch reaches that branch. Variables that Vercel projects share are included. A value of the Vercel type "sensitive" or "secret" is a secret; every other value is a config variable.
  domains         Each environment gets its domains and redirects of Vercel. The site stays on Vercel until the DNS record of the domain changes: the Domains section of the settings lists each record. The address on deployyy.app stays the primary domain.

Vercel never returns a variable of the type Secret (Sensitive). A person types these values, or --production-env, --preview-env and --branch-env bring the values from a .env file. The command reads only the missing keys from the files.

The import starts no cron job of Vercel.

The system variables of Vercel, such as VERCEL_URL and VERCEL_ENV, do not exist on Deployyy. DEPLOYYY_URL and DEPLOYYY_ENV hold the address and the level.

The command calls the Vercel CLI, which keeps the sign-in at Vercel: npm install --global vercel@latest, then vercel login.`,
		Example: `  deployyy import vercel
  deployyy import vercel --vercel-team acme-vercel --team acme > report.txt
  deployyy import vercel web docs --vercel-team acme-vercel --team acme --create --production-env production.env --preview-env preview.env`,
		RunE: func(command *cobra.Command, names []string) error {
			ctx := command.Context()
			if create && len(names) == 0 {
				return errors.New("--create needs the name of each Vercel project to import")
			}
			interactive := !create && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
			if !interactive && (vercelTeam == "" || team == "") {
				return errors.New("Without a terminal, the import needs --vercel-team and --team")
			}
			ask := func(field huh.Field) error {
				keys := huh.NewDefaultKeyMap()
				for _, search := range [][3]*key.Binding{
					{&keys.Select.Filter, &keys.Select.SetFilter, &keys.Select.ClearFilter},
					{&keys.MultiSelect.Filter, &keys.MultiSelect.SetFilter, &keys.MultiSelect.ClearFilter},
				} {
					search[0].SetHelp("/", "search")
					search[1].SetHelp("enter", "end search")
					search[2].SetHelp("esc", "clear search")
				}
				keys.MultiSelect.Toggle.SetHelp("space", "select")
				theme := huh.ThemeFunc(func(dark bool) *huh.Styles {
					styles := huh.ThemeCharm(dark)
					styles.Help.ShortKey, styles.Help.ShortDesc = styles.Focused.Option, styles.Focused.Description
					return styles
				})
				err := huh.NewForm(huh.NewGroup(field)).WithKeyMap(keys).WithTheme(theme).WithAccessible(os.Getenv("ACCESSIBLE") != "").RunWithContext(ctx)
				if errors.Is(err, huh.ErrUserAborted) {
					return context.Canceled
				}
				return err
			}
			// attached runs a program that talks with the person.
			attached := func(name string, arguments ...string) error {
				program := exec.CommandContext(ctx, name, arguments...)
				program.Stdin, program.Stdout, program.Stderr = os.Stdin, os.Stderr, os.Stderr
				return program.Run()
			}

			// An older Vercel CLI has no command api, and deploys the folder "api" instead.
			current := func() bool {
				help, _ := exec.CommandContext(ctx, "vercel", "api", "--help").CombinedOutput()
				return strings.Contains(string(help), "vercel api [endpoint]")
			}
			if !current() {
				outdated := errors.New("The import needs the newest Vercel CLI. Run: npm install --global vercel@latest")
				if !interactive {
					return outdated
				}
				install := true
				if err := ask(huh.NewConfirm().Title("Install the newest Vercel CLI").Description("npm install --global vercel@latest").Affirmative("Install").Negative("Cancel").Value(&install)); err != nil {
					return err
				}
				if !install {
					return context.Canceled
				}
				if err := attached("npm", "install", "--global", "vercel@latest"); err != nil {
					return err
				}
				if !current() {
					return outdated
				}
			}
			// A signed-out "vercel api" waits for a sign-in in the browser.
			if exec.CommandContext(ctx, "vercel", "whoami", "--non-interactive").Run() != nil {
				if !interactive {
					return errors.New("Not signed in at Vercel. Run: vercel login")
				}
				if err := attached("vercel", "login"); err != nil {
					return err
				}
			}
			productionValues, err := readDotEnv(productionFile)
			if err != nil {
				return err
			}
			previewValues, err := readDotEnv(previewFile)
			if err != nil {
				return err
			}
			branchValues := map[string]map[string]string{}
			for branch, file := range branchFiles {
				if branchValues[branch], err = readDotEnv(file); err != nil {
					return err
				}
			}

			type deployyyTeam struct {
				Slug, Name   string
				ViewerAccess struct{ MembershipRoles []string }
			}
			readTeams := func() ([]deployyyTeam, error) {
				read, err := query[struct {
					Viewer *struct{ Teams page[deployyyTeam] }
				}](ctx, `{ viewer { teams { nodes { slug name viewerAccess { membershipRoles } } } } }`, nil)
				if err != nil || read.Viewer == nil {
					return nil, err
				}
				return read.Viewer.Teams.Nodes, nil
			}
			teams, err := readTeams()
			if errors.As(err, new(signedOut)) && interactive {
				if err := loginCommand().RunE(command, nil); err != nil {
					return err
				}
				teams, err = readTeams()
			}
			if err != nil {
				return err
			}

			// pick asks for one of several options. One option needs no question.
			pick := func(title string, options []huh.Option[string], value *string) error {
				if *value != "" {
					return nil
				}
				if len(options) == 0 {
					return fmt.Errorf("The account has no %s", title)
				}
				if len(options) == 1 {
					*value = options[0].Value
					return nil
				}
				slices.SortFunc(options, func(one, other huh.Option[string]) int {
					return strings.Compare(strings.ToLower(one.Key), strings.ToLower(other.Key))
				})
				if err := ask(huh.NewSelect[string]().Title(title).Options(options...).Value(value)); err != nil {
					return err
				}
				fmt.Printf("%s: %s\n", title, *value)
				return nil
			}
			if vercelTeam == "" {
				listed, err := vercelAPI[struct{ Teams []struct{ Slug, Name string } }](ctx, "", "/v2/teams?limit=100")
				if err != nil {
					return err
				}
				options := []huh.Option[string]{}
				for _, one := range listed.Teams {
					options = append(options, huh.NewOption(one.Name, one.Slug))
				}
				if err := pick("Vercel team", options, &vercelTeam); err != nil {
					return err
				}
			}
			options := []huh.Option[string]{}
			for _, one := range teams {
				// A platform admin reaches each team. The question lists the teams of the person.
				if len(one.ViewerAccess.MembershipRoles) > 0 {
					options = append(options, huh.NewOption(one.Name, one.Slug))
				}
			}
			if err := pick("Deployyy team", options, &team); err != nil {
				return err
			}
			target, err := query[struct {
				Team *struct{ ID string }
			}](ctx, `query ($team: String!) { team(slug: $team) { id } }`, map[string]any{"team": team})
			if err != nil {
				return err
			}
			if target.Team == nil {
				return fmt.Errorf("No team %s", team)
			}
			teamID := target.Team.ID

			projects := []vercelProject{}
			for from := ""; ; {
				listed, err := vercelAPI[struct {
					Projects   []vercelProject
					Pagination struct{ Next json.Number }
				}](ctx, vercelTeam, "/v10/projects?limit=100"+from)
				if err != nil {
					return err
				}
				projects = append(projects, listed.Projects...)
				if listed.Pagination.Next == "" {
					break
				}
				from = "&from=" + listed.Pagination.Next.String()
			}
			for _, name := range names {
				if !slices.ContainsFunc(projects, func(one vercelProject) bool { return one.Name == name }) {
					return fmt.Errorf("Vercel team %s has no project %s", vercelTeam, name)
				}
			}
			if interactive && len(names) == 0 {
				listed := slices.DeleteFunc(slices.Clone(projects), func(one vercelProject) bool {
					return one.Link == nil || !strings.HasPrefix(one.Link.Type, "github")
				})
				if len(listed) == 0 {
					return fmt.Errorf("Vercel team %s has no project with a GitHub repository", vercelTeam)
				}
				// The projects of the repository of the current folder stand first and are selected.
				// Below the root directory of a project, only that project is selected.
				remotes, _ := exec.CommandContext(ctx, "git", "config", "--get-regexp", `^remote\..*\.url$`).Output()
				folder, _ := exec.CommandContext(ctx, "git", "rev-parse", "--show-prefix").Output()
				ranks, width := map[string]int{}, 0
				for _, one := range listed {
					width = max(width, len(one.Name))
					for _, remote := range githubRemote.FindAllStringSubmatch(string(remotes), -1) {
						if strings.EqualFold(remote[1], one.Link.Org+"/"+one.Link.Repo) {
							ranks[one.Name] = 1
							if root := one.root(); root != "" && strings.HasPrefix(string(folder), root+"/") {
								ranks[one.Name] = 2
							}
							break
						}
					}
				}
				slices.SortFunc(listed, func(one, other vercelProject) int {
					return cmp.Or(ranks[other.Name]-ranks[one.Name], strings.Compare(strings.ToLower(one.Name), strings.ToLower(other.Name)))
				})
				options := []huh.Option[string]{}
				for _, one := range listed {
					rank := ranks[one.Name]
					if rank > 0 && rank == ranks[listed[0].Name] {
						names = append(names, one.Name)
					}
					options = append(options, huh.NewOption(strings.TrimSpace(fmt.Sprintf("%-*s  %s/%s  %s", width, one.Name, one.Link.Org, one.Link.Repo, one.root())), one.Name))
				}
				field := huh.NewMultiSelect[string]().Title("Vercel projects").Options(options...).Height(min(len(options), 15) + 2).Value(&names).
					Validate(func(names []string) error {
						if len(names) == 0 {
							return errors.New("No project selected")
						}
						return nil
					})
				if others := len(projects) - len(options); others > 0 {
					field.Description(fmt.Sprintf("Without a GitHub repository, not listed: %d", others))
				}
				if err := ask(field); err != nil {
					return err
				}
			}
			if len(names) > 0 {
				projects = slices.DeleteFunc(projects, func(one vercelProject) bool { return !slices.Contains(names, one.Name) })
			}

			// Eight projects at a time: each read starts the Vercel CLI.
			imports, failures := make([]*vercelImport, len(projects)), make([]error, len(projects))
			turns := make(chan struct{}, 8)
			var reads sync.WaitGroup
			for index, project := range projects {
				one := &vercelImport{project: project}
				imports[index] = one
				reads.Go(func() {
					turns <- struct{}{}
					defer func() { <-turns }()
					fmt.Fprintf(os.Stderr, "Reading %s\n", project.Name)
					branches, err := one.readDomains(ctx, vercelTeam)
					if err == nil {
						err = one.readVariables(ctx, vercelTeam, branches, productionValues, previewValues, branchValues)
					}
					if err == nil {
						err = one.readCode(ctx, vercelTeam, teamID)
					}
					if err != nil {
						failures[index] = fmt.Errorf("%s: %w", project.Name, err)
					}
				})
			}
			reads.Wait()
			if err := errors.Join(failures...); err != nil {
				return err
			}
			// The projects of the team by slug, and the picked project of each repository.
			existing, picked := map[string]string{}, map[string]string{}
			if interactive && projectSlug == "" {
				read, err := query[struct {
					Team struct {
						Projects page[struct{ Slug, DisplayName string }]
					}
				}](ctx, `query ($team: String!) { team(slug: $team) { projects(filter: { state: ACTIVE }, first: 200) { nodes { slug displayName } } } }`, map[string]any{"team": team})
				if err != nil {
					return err
				}
				for _, one := range read.Team.Projects.Nodes {
					existing[one.Slug] = cmp.Or(one.DisplayName, one.Slug)
				}
				slugs := slices.SortedFunc(maps.Keys(existing), func(one, other string) int {
					return strings.Compare(strings.ToLower(existing[one]), strings.ToLower(existing[other]))
				})
				for _, one := range imports {
					if one.refusal != "" {
						continue
					}
					repository := one.project.Link.Org + "/" + one.project.Link.Repo
					if picked[repository] != "" || len(existing) == 0 {
						continue
					}
					slug, options := slugOf(one.project.Link.Repo, 38), []huh.Option[string]{}
					if existing[slug] == "" {
						options = append(options, huh.NewOption("New project "+slug, slug))
					}
					for _, other := range slugs {
						label := existing[other]
						if label != other {
							label += " (" + other + ")"
						}
						options = append(options, huh.NewOption(label, other))
					}
					if err := ask(huh.NewSelect[string]().Title("Deployyy project of " + repository).Options(options...).Height(min(len(options), 15) + 1).Value(&slug)); err != nil {
						return err
					}
					picked[repository] = slug
				}
			}

			blocked, taken := 0, map[string]string{}
			for _, one := range imports {
				if one.project.Link != nil {
					one.projectSlug = cmp.Or(projectSlug, picked[one.project.Link.Org+"/"+one.project.Link.Repo], slugOf(one.project.Link.Repo, 38))
					// <app>-<project> is the address of the app: 40 characters at most.
					one.slug = slugOf(one.project.Name, 39-len(one.projectSlug))
				}
				if one.refusal == "" {
					path := one.projectSlug + "/" + one.slug
					if one.slug == "" {
						one.refusal = "The project name " + one.projectSlug + " leaves no room for the name of the app. Name a shorter project with --project"
					} else if taken[path] != "" {
						one.refusal = "Vercel project " + taken[path] + " has the same app name " + path + ". Import one of the two with --project"
					}
					taken[path] = one.project.Name
				}
				if one.refusal == "" {
					if err := one.pickConnections(interactive, ask); err != nil {
						return err
					}
				}
				one.print(team)
				if one.refusal != "" || len(one.missing) > 0 {
					blocked++
				}
			}
			if interactive {
				ready := []*vercelImport{}
				for _, one := range imports {
					if one.refusal != "" {
						continue
					}
					if err := one.askMissing(ask); err != nil {
						return err
					}
					if len(one.missing) == 0 {
						ready = append(ready, one)
					}
				}
				if len(ready) == 0 {
					return errors.New("Nothing is created: no project can be imported yet")
				}
				for !create {
					lines := []string{}
					for _, one := range ready {
						branches := []string{}
						for _, environment := range one.environments {
							branches = append(branches, environment.branch)
						}
						lines = append(lines, team+"/"+one.projectSlug+"/"+one.slug+": "+strings.Join(branches, ", "))
					}
					title, answer := fmt.Sprintf("Create %d apps", len(ready)), "cancel"
					if len(ready) == 1 {
						title = "Create 1 app"
					}
					if err := ask(huh.NewSelect[string]().Title(title).Description(strings.Join(lines, "\n")).Options(
						huh.NewOption("Create", "create"), huh.NewOption("Change names", "names"), huh.NewOption("Cancel", "cancel"),
					).Value(&answer)); err != nil {
						return err
					}
					switch answer {
					case "cancel":
						return context.Canceled
					case "create":
						create = true
					case "names":
						for _, one := range ready {
							// <app>-<project> is the address of the app: 40 characters at most.
							if existing[one.projectSlug] != "" {
								// A picked project keeps its name.
							} else if err := ask(huh.NewInput().Title("Project of " + one.project.Name).Value(&one.projectSlug).Validate(func(name string) error {
								if name == "" || name != slugOf(name, 38) {
									return errors.New("A name has 1 to 38 lowercase letters, digits and dashes")
								}
								return nil
							})); err != nil {
								return err
							}
							room := 39 - len(one.projectSlug)
							one.slug = slugOf(one.slug, room)
							if err := ask(huh.NewInput().Title("App of " + one.project.Name).Value(&one.slug).Validate(func(name string) error {
								if name == "" || name != slugOf(name, room) {
									return fmt.Errorf("A name has 1 to %d lowercase letters, digits and dashes", room)
								}
								for _, other := range ready {
									if other != one && other.projectSlug == one.projectSlug && other.slug == name {
										return fmt.Errorf("Vercel project %s has the same name", other.project.Name)
									}
								}
								return nil
							})); err != nil {
								return err
							}
						}
					}
				}
				imports, blocked = ready, 0
			}
			if !create {
				return nil
			}
			if blocked > 0 {
				return fmt.Errorf("Nothing is created: %d of %d projects cannot be imported yet", blocked, len(imports))
			}

			// Each value is read before the first write.
			for _, one := range imports {
				if err := one.readValues(ctx, vercelTeam); err != nil {
					return err
				}
			}
			for _, one := range imports {
				if err := one.create(ctx, team, teamID); err != nil {
					return fmt.Errorf("%s: %w", one.project.Name, err)
				}
			}
			return nil
		},
	}
	vercel.Flags().StringVar(&vercelTeam, "vercel-team", "", "the slug of the team on Vercel")
	vercel.Flags().StringVar(&team, "team", "", "the slug of the team on Deployyy")
	vercel.Flags().BoolVar(&create, "create", false, "create the apps without a question")
	vercel.Flags().StringVar(&projectSlug, "project", "", "the slug of a new or existing project for the apps (default: the name of the repository)")
	vercel.Flags().StringVar(&productionFile, "production-env", "", "a .env file with the missing values of production")
	vercel.Flags().StringVar(&previewFile, "preview-env", "", "a .env file with the missing values of staging and previews")
	vercel.Flags().StringToStringVar(&branchFiles, "branch-env", nil, "a .env file with the missing values of one branch, as <branch>=<file>")
	parent.AddCommand(vercel)
	return parent
}

// fill gives each missing variable the value that read returns. A variable without a value stays missing.
func (one *vercelImport) fill(read func(importedVariable) string) {
	one.missing = slices.DeleteFunc(one.missing, func(variable importedVariable) bool {
		if variable.Value = read(variable); variable.Value == "" {
			return false
		}
		one.variables = append(one.variables, variable)
		return true
	})
}

// askMissing asks for the missing values of the project. A skipped project keeps its missing values.
func (one *vercelImport) askMissing(ask func(huh.Field) error) error {
	for len(one.missing) > 0 {
		source, lines := "", []string{}
		for _, variable := range one.missing {
			lines = append(lines, variable.name())
		}
		lines = append(lines, "", "The Vercel CLI cannot download the value of a Secret variable")
		if err := ask(huh.NewSelect[string]().Title("Missing values of "+one.project.Name).Description(strings.Join(lines, "\n")).Options(
			huh.NewOption("Type each value", "type"),
			huh.NewOption("Read a .env file", "file"),
			huh.NewOption("Skip "+one.project.Name, "skip"),
		).Value(&source)); err != nil {
			return err
		}
		switch source {
		case "skip":
			return nil
		case "type":
			typed := map[string]string{}
			for _, variable := range one.missing {
				value := ""
				if err := ask(huh.NewInput().Title(variable.name()).EchoMode(huh.EchoModePassword).Value(&value).Validate(func(value string) error {
					if strings.HasPrefix(value, "-----BEGIN") {
						return errors.New("A value of several lines needs a .env file")
					}
					return nil
				})); err != nil {
					return err
				}
				typed[variable.name()] = value
			}
			one.fill(func(variable importedVariable) string { return typed[variable.name()] })
		case "file":
			scopes := []string{}
			for _, variable := range one.missing {
				if !slices.Contains(scopes, variable.scope()) {
					scopes = append(scopes, variable.scope())
				}
			}
			for _, scope := range scopes {
				reaches := func(variable importedVariable) bool { return variable.scope() == scope }
				file, title := "", ".env file of "+scope
				if err := ask(huh.NewInput().Title(title).Value(&file).Validate(func(file string) error {
					if file == "" {
						return errors.New("No file")
					}
					_, err := readDotEnv(file)
					return err
				})); err != nil {
					return err
				}
				values, err := readDotEnv(file)
				if err != nil {
					return err
				}
				one.fill(func(variable importedVariable) string {
					if !reaches(variable) {
						return ""
					}
					return values[variable.Key]
				})
			}
		}
	}
	return nil
}

// scope is what the value reaches, in words: a branch, or the levels.
func (variable importedVariable) scope() string {
	if variable.GitBranch != "" {
		return "branch " + variable.GitBranch
	}
	levels := []string{}
	for _, level := range variable.levels {
		levels = append(levels, levelNames[level])
	}
	return strings.Join(levels, " and ")
}

func (variable importedVariable) name() string { return variable.Key + " (" + variable.scope() + ")" }

// label is the branch with the application in its code.
func (environment *importedEnvironment) label() string {
	if environment.application == "" {
		return environment.branch
	}
	return environment.branch + " (" + environment.application + ")"
}

// readVariables lists the variables of the project and the shared variables that reach the project, without the values. customBranches holds the branch of each custom environment.
func (one *vercelImport) readVariables(ctx context.Context, vercelTeam string, customBranches map[string]string, production, preview map[string]string, ofBranch map[string]map[string]string) error {
	own, err := vercelAPI[struct{ Envs []vercelVariable }](ctx, vercelTeam, "/v10/projects/"+one.project.ID+"/env")
	if err != nil {
		return err
	}
	shared, err := vercelAPI[struct {
		Data       []vercelVariable
		Pagination struct{ Next json.Number }
	}](ctx, vercelTeam, "/v1/env?projectId="+one.project.ID)
	if err != nil {
		return err
	}
	if shared.Pagination.Next != "" {
		return fmt.Errorf("Project %s has more than one page of shared variables", one.project.Name)
	}
	// The levels that a variable of the project covers for each key: the shared variable of that key does not reach them.
	covered := map[string][]string{}
	custom, atVercel := []string{}, []string{}
	place := func(variable vercelVariable, address string, levels []string) {
		covers := variable.Key + "\n" + variable.GitBranch
		levels = slices.DeleteFunc(levels, func(level string) bool { return slices.Contains(covered[covers], level) })
		covered[covers] = append(covered[covers], levels...)
		if len(levels) == 0 {
			return
		}
		if variable.Type != "sensitive" && variable.Type != "secret" && variable.Visibility != "secret" {
			one.variables = append(one.variables, importedVariable{variable, address, levels})
			return
		}
		// A Secret: each group of levels takes the value of its own file.
		for _, group := range []struct {
			levels []string
			values map[string]string
		}{{[]string{"PRODUCTION"}, production}, {[]string{"STAGING", "PREVIEW"}, preview}, {[]string{"DEVELOPMENT"}, nil}} {
			reached := slices.DeleteFunc(slices.Clone(levels), func(level string) bool { return !slices.Contains(group.levels, level) })
			if len(reached) == 0 {
				continue
			}
			values := group.values
			if variable.GitBranch != "" {
				values = ofBranch[variable.GitBranch]
			} else if values == nil {
				one.notes = append(one.notes, variable.Key+" of development is a Secret: add the value after the import")
				continue
			}
			filled := importedVariable{variable, "", reached}
			if filled.Value = values[variable.Key]; filled.Value == "" {
				one.missing = append(one.missing, filled)
			} else {
				one.variables = append(one.variables, filled)
			}
		}
	}
	add := func(variable vercelVariable, address string) {
		if variable.Type == "system" {
			return
		}
		if variable.EdgeConfigID != "" || variable.ContentHint != nil && strings.HasPrefix(variable.ContentHint.Type, "blob-") {
			atVercel = append(atVercel, variable.Key)
		}
		// The ciphertext of the list is no value.
		variable.Value = ""
		for _, id := range variable.CustomEnvironmentIDs {
			if customBranches[id] == "" {
				custom = append(custom, variable.Key)
				continue
			}
			ofCustom := variable
			ofCustom.GitBranch = customBranches[id]
			place(ofCustom, address, []string{"STAGING", "PREVIEW"})
		}
		levels := []string{}
		for _, target := range variable.Target {
			levels = append(levels, map[string][]string{"production": {"PRODUCTION"}, "preview": {"STAGING", "PREVIEW"}, "development": {"DEVELOPMENT"}}[target]...)
		}
		if variable.GitBranch != "" {
			levels = slices.DeleteFunc(levels, func(level string) bool { return level != "STAGING" && level != "PREVIEW" })
		}
		place(variable, address, levels)
	}
	for _, variable := range own.Envs {
		add(variable, "/v1/projects/"+one.project.ID+"/env/"+variable.ID)
	}
	for _, variable := range shared.Data {
		add(variable, "/v1/env/"+variable.ID)
	}
	if len(custom) > 0 {
		one.notes = append(one.notes, "The values of a custom environment of several branches are not imported: "+strings.Join(custom, ", "))
	}
	if len(atVercel) > 0 {
		one.notes = append(one.notes, "The data of Vercel Blob and Edge Config stays at Vercel, and the app keeps reading that data: "+strings.Join(atVercel, ", "))
	}
	return nil
}

// environment returns the environment of a branch, and adds the environment on its first use.
func (one *vercelImport) environment(branch string) *importedEnvironment {
	for _, environment := range one.environments {
		if environment.branch == branch {
			return environment
		}
	}
	environment := &importedEnvironment{branch: branch}
	one.environments = append(one.environments, environment)
	return environment
}

// readDomains lists the environments of the project with their domains, and returns the branch of each custom environment by its ID. The branch of production is empty until readCode.
func (one *vercelImport) readDomains(ctx context.Context, vercelTeam string) (map[string]string, error) {
	custom, err := vercelAPI[struct {
		Environments []struct {
			ID, Slug, Type string
			BranchMatcher  *struct{ Type, Pattern string }
		}
	}](ctx, vercelTeam, "/v9/projects/"+one.project.ID+"/custom-environments")
	if err != nil {
		return nil, err
	}
	one.environment("")
	branches := map[string]string{}
	for _, environment := range custom.Environments {
		if environment.Type != "preview" {
			continue
		}
		if matcher := environment.BranchMatcher; matcher != nil && matcher.Type == "equals" {
			branches[environment.ID] = matcher.Pattern
			one.environment(matcher.Pattern)
		} else {
			one.notes = append(one.notes, "Custom environment "+environment.Slug+" names no single branch and is not imported")
		}
	}
	type redirect struct{ branch, host, to string }
	redirects := []redirect{}
	for until := ""; ; {
		listed, err := vercelAPI[struct {
			Domains []struct {
				Name, Redirect, GitBranch, CustomEnvironmentID string
				Verified                                       bool
			}
			Pagination struct{ Next json.Number }
		}](ctx, vercelTeam, "/v9/projects/"+one.project.ID+"/domains?limit=100"+until)
		if err != nil {
			return nil, err
		}
		for _, domain := range listed.Domains {
			branch := cmp.Or(domain.GitBranch, branches[domain.CustomEnvironmentID])
			switch {
			case strings.HasSuffix(domain.Name, ".vercel.app"):
			case !domain.Verified:
				one.notes = append(one.notes, fmt.Sprintf("Domain %s is not verified at Vercel and is not imported", domain.Name))
			case domain.CustomEnvironmentID != "" && branch == "":
				one.notes = append(one.notes, fmt.Sprintf("Domain %s belongs to a custom environment of several branches and is not imported", domain.Name))
			case domain.Redirect != "":
				redirects = append(redirects, redirect{branch, domain.Name, domain.Redirect})
			default:
				environment := one.environment(branch)
				environment.domains = append(environment.domains, importedDomain{host: domain.Name})
			}
		}
		if listed.Pagination.Next == "" {
			break
		}
		until = "&until=" + listed.Pagination.Next.String()
	}
	// A redirect stands in the environment that serves its target.
	for _, from := range redirects {
		index := slices.IndexFunc(one.environments, func(environment *importedEnvironment) bool {
			return slices.Contains(environment.domains, importedDomain{host: from.to})
		})
		if index < 0 {
			one.notes = append(one.notes, fmt.Sprintf("Domain %s redirects to %s, which is no domain of the project: the redirect is not imported", from.host, from.to))
			continue
		}
		one.environments[index].domains = append(one.environments[index].domains, importedDomain{from.host, from.to})
	}
	return branches, nil
}

// placeEnvironments finds the branch of production, and drops each other environment whose branch does not hold the root directory.
func (one *vercelImport) placeEnvironments(ctx context.Context, repository, root string) (string, error) {
	configured, live := cmp.Or(one.project.Link.ProductionBranch, "main"), ""
	if one.project.Targets.Production != nil {
		live = one.project.Targets.Production.Meta.GithubCommitRef
	}
	branches := []string{configured}
	for _, branch := range append([]string{live}, slices.Collect(func(yield func(string) bool) {
		for _, environment := range one.environments {
			if !yield(environment.branch) {
				return
			}
		}
	})...) {
		if branch != "" && !slices.Contains(branches, branch) {
			branches = append(branches, branch)
		}
	}
	// HEAD is the default branch.
	parameters, fields := "$repository: String!, $root: String!, $head: String!", `defaultBranchRef { name }
      folderHead: object(expression: $head) { __typename }
      codeHead: application(rootDirectory: $root) { name }`
	values := map[string]any{"repository": repository, "root": root, "head": "HEAD:" + root}
	for index, branch := range branches {
		parameters += fmt.Sprintf(", $branch%d: String!, $folder%d: String!", index, index)
		fields += fmt.Sprintf(`
      folder%d: object(expression: $folder%d) { __typename }
      code%d: application(rootDirectory: $root, branch: $branch%d) { name }`, index, index, index, index)
		values[fmt.Sprintf("branch%d", index)], values[fmt.Sprintf("folder%d", index)] = branch, branch+":"+root
	}
	read, err := query[struct {
		Viewer *struct {
			GitHubRepository map[string]*struct{ Name string }
		}
	}](ctx, "query ("+parameters+") {\n  viewer {\n    githubRepository(nameWithOwner: $repository) {\n      "+fields+"\n    }\n  }\n}", values)
	if err != nil {
		one.refusal = "The code of " + repository + " is not readable: " + err.Error()
		return "", nil
	}
	if read.Viewer == nil || read.Viewer.GitHubRepository == nil {
		one.refusal = "Deployyy has no access to " + repository + ". Connect GitHub in the account settings and install https://github.com/apps/deployyy-platform/installations/new"
		return "", nil
	}
	facts := read.Viewer.GitHubRepository
	// The branches with the root directory, by name.
	found := map[string]*importedEnvironment{}
	note := func(branch, key string) {
		if facts["folder"+key] == nil {
			return
		}
		found[branch] = &importedEnvironment{branch: branch}
		if application := facts["code"+key]; application != nil {
			found[branch].application = application.Name
		}
	}
	for index, branch := range branches {
		note(branch, strconv.Itoa(index))
	}
	fallback := ""
	if facts["defaultBranchRef"] != nil {
		fallback = facts["defaultBranchRef"].Name
		note(fallback, "Head")
	}
	where := func(branch string) string {
		if root == "" {
			return "Branch " + branch + " of " + repository + " does not exist"
		}
		return "Folder " + root + " does not exist on branch " + branch + " of " + repository
	}
	// Visitors see the live branch, also when the settings of Vercel name another branch.
	var production *importedEnvironment
	for _, branch := range []string{live, configured, fallback} {
		if production == nil {
			production = found[branch]
		}
	}
	switch {
	case production == nil:
		one.refusal = where(configured)
		return "", nil
	case production.branch == configured:
	case production.branch == live:
		one.notes = append(one.notes, "The settings of Vercel name branch "+configured+", and the live site comes from "+live+": production follows "+live)
	default:
		one.notes = append(one.notes, where(configured)+": production follows "+production.branch)
	}
	// The branch of production can also have a domain of its own on Vercel.
	placed := []*importedEnvironment{production}
	production.domains = one.environments[0].domains
	for _, environment := range one.environments[1:] {
		switch at := found[environment.branch]; {
		case environment.branch == production.branch:
			production.domains = append(production.domains, environment.domains...)
		case at == nil:
			one.notes = append(one.notes, where(environment.branch)+": the environment is not imported")
		default:
			at.domains = environment.domains
			placed = append(placed, at)
		}
	}
	one.environments = placed
	staging := func(branch string) bool {
		return slices.ContainsFunc(placed[1:], func(environment *importedEnvironment) bool { return environment.branch == branch })
	}
	// A branch variable reaches one level on Deployyy: staging for a lasting branch environment, else preview.
	narrow := func(variables []importedVariable) {
		for index := range variables {
			if variables[index].GitBranch == "" {
				continue
			}
			if staging(variables[index].GitBranch) {
				variables[index].levels = []string{"STAGING"}
			} else {
				variables[index].levels = []string{"PREVIEW"}
			}
		}
	}
	narrow(one.variables)
	narrow(one.missing)
	// A missing value of a branch without a lasting environment stops no import.
	one.missing = slices.DeleteFunc(one.missing, func(variable importedVariable) bool {
		if variable.GitBranch == "" || staging(variable.GitBranch) {
			return false
		}
		one.notes = append(one.notes, fmt.Sprintf("%s of branch %s is a Secret: add the value after the import", variable.Key, variable.GitBranch))
		return true
	})
	return production.branch, nil
}

// readCode reads the recipe of the repository and the files that decide what Deployyy runs, and fills the app.
func (one *vercelImport) readCode(ctx context.Context, vercelTeam, teamID string) error {
	project := one.project
	if project.Link == nil {
		one.refusal = "The Vercel project has no Git repository"
		return nil
	}
	if !strings.HasPrefix(project.Link.Type, "github") || project.Link.Type == "github-custom-host" {
		one.refusal = "Deployyy imports from GitHub. The code of the project is at " + project.Link.Type
		return nil
	}
	repository, root := project.Link.Org+"/"+project.Link.Repo, project.root()
	branch, err := one.placeEnvironments(ctx, repository, root)
	if err != nil || one.refusal != "" {
		return err
	}
	source := map[string]any{"import": map[string]any{"repository": repository, "branch": branch, "rootDirectory": root}}
	at := func(file string) string {
		if root == "" {
			return branch + ":" + file
		}
		return strings.TrimSuffix(branch+":"+root+"/"+file, "/")
	}
	type blob struct{ Text string }
	read, err := query[struct {
		Viewer *struct {
			GitHubRepository *struct {
				Folder                                                    *struct{ Entries []struct{ Name string } }
				Package, Vercel, ConfigJS, ConfigMJS, ConfigTS, ConfigMTS *blob
			}
		}
	}](ctx, `query ($repository: String!, $folder: String!, $package: String!, $vercel: String!, $js: String!, $mjs: String!, $ts: String!, $mts: String!) {
  viewer {
    githubRepository(nameWithOwner: $repository) {
      folder: object(expression: $folder) { ... on GitHub_Tree { entries { name } } }
      package: object(expression: $package) { ... on GitHub_Blob { text } }
      vercel: object(expression: $vercel) { ... on GitHub_Blob { text } }
      configJS: object(expression: $js) { ... on GitHub_Blob { text } }
      configMJS: object(expression: $mjs) { ... on GitHub_Blob { text } }
      configTS: object(expression: $ts) { ... on GitHub_Blob { text } }
      configMTS: object(expression: $mts) { ... on GitHub_Blob { text } }
    }
  }
}`, map[string]any{"repository": repository, "folder": at(""), "package": at("package.json"), "vercel": at("vercel.json"), "js": at("next.config.js"), "mjs": at("next.config.mjs"), "ts": at("next.config.ts"), "mts": at("next.config.mts")})
	if err != nil {
		one.refusal = "The code of " + repository + " is not readable: " + err.Error()
		return nil
	}
	if read.Viewer == nil || read.Viewer.GitHubRepository == nil || read.Viewer.GitHubRepository.Folder == nil {
		return fmt.Errorf("The code of %s changed during the import. Start the import again", repository)
	}
	code := read.Viewer.GitHubRepository

	for _, config := range []*blob{code.ConfigJS, code.ConfigMJS, code.ConfigTS, code.ConfigMTS} {
		if config == nil {
			continue
		}
		if staticExport.MatchString(config.Text) {
			one.refusal = "The Next.js config sets output: 'export'. Deployyy runs Next.js as a server. Remove output: 'export'"
			return nil
		}
		if ownCacheHandler.MatchString(config.Text) {
			one.notes = append(one.notes, "The Next.js config sets its own cache handler: the shared page cache of Deployyy is not used")
		}
	}

	options, err := query[struct {
		Node *struct {
			AppCreationOptions *struct {
				Recipe struct{ Name, DisplayName string }
				Images []struct {
					Name         string
					Traits       []string
					StaticOutput bool
				}
				Processes []struct {
					Name, Kind string
					Traits     []string
				}
				ConnectionEntries []string
				Connections       []connectionOption
			}
		}
	}](ctx, `query ($team: ID!, $source: AppSourceInput!) {
  node(id: $team) {
    ... on Team {
      appCreationOptions(source: $source) {
        recipe { name displayName }
        images { name traits staticOutput }
        processes { name kind traits }
        connectionEntries
        connections {
          name
          entry
          branches
          defaultBranch
          app {
            id
            slug
            displayName
            project { slug displayName }
          }
        }
      }
    }
  }
}`, map[string]any{"team": teamID, "source": source})
	if err != nil {
		one.refusal = err.Error()
		return nil
	}
	if options.Node == nil || options.Node.AppCreationOptions == nil {
		one.refusal = "No recipe runs the code in " + repository
		return nil
	}
	one.connectionEntries = options.Node.AppCreationOptions.ConnectionEntries
	one.connectionOptions = options.Node.AppCreationOptions.Connections
	one.environments[0].application = cmp.Or(one.environments[0].application, options.Node.AppCreationOptions.Recipe.DisplayName)

	var manifest struct {
		Dependencies, DevDependencies map[string]string
		Scripts                       struct{ Start string }
		Engines                       struct{ Node string }
	}
	if code.Package != nil {
		if err := json.Unmarshal([]byte(code.Package.Text), &manifest); err != nil {
			one.notes = append(one.notes, "package.json is no valid JSON")
		}
	}
	for name, replacement := range vercelPackages {
		if manifest.Dependencies[name] != "" || manifest.DevDependencies[name] != "" {
			one.notes = append(one.notes, fmt.Sprintf("%s builds for Vercel only: replace the package with %s", name, replacement))
		}
	}
	for _, name := range []string{"@vercel/analytics", "@vercel/speed-insights"} {
		if manifest.Dependencies[name] != "" {
			one.notes = append(one.notes, name+" sends no data outside Vercel")
		}
	}

	if major := firstNumber.FindString(manifest.Dependencies["next"]); len(major) > 0 && len(major) < 3 {
		if number, _ := strconv.Atoi(major); number < 12 {
			one.refusal = "Next.js " + major + " makes no standalone server. Upgrade the code to Next.js 12.2 or later"
			return nil
		}
	}

	// A deployment holds a nodeVersion when engines.node of its code decided the version. Else the settings of the deployment decided.
	if production := project.Targets.Production; production != nil {
		deployment, err := vercelAPI[struct {
			NodeVersion     string
			ProjectSettings struct{ NodeVersion string }
		}](ctx, vercelTeam, "/v13/deployments/"+production.ID)
		if err != nil {
			return err
		}
		one.node = cmp.Or(deployment.NodeVersion, deployment.ProjectSettings.NodeVersion)
	} else if manifest.Engines.Node == "" {
		one.node = project.NodeVersion
	}
	one.node = strings.TrimSuffix(one.node, ".x")

	images, processes := []map[string]any{}, []map[string]any{}
	for _, image := range options.Node.AppCreationOptions.Images {
		if !slices.Contains(image.Traits, "NODE") {
			continue
		}
		choices := map[string]any{"name": image.Name}
		if project.InstallCommand != "" {
			choices["installCommand"] = project.InstallCommand
		}
		if project.BuildCommand != "" {
			choices["buildCommand"] = project.BuildCommand
		}
		static := staticOutputs[project.Framework]
		if project.OutputDirectory != "" && (static != "" || project.Framework == "") {
			static = project.OutputDirectory
		}
		if image.StaticOutput && static != "" {
			choices["outputDirectory"] = static
		} else if image.StaticOutput && manifest.Scripts.Start == "" {
			if project.Framework == "nuxtjs" {
				for _, process := range options.Node.AppCreationOptions.Processes {
					if process.Kind == "WEB" && slices.Contains(process.Traits, "NODE") {
						processes = append(processes, map[string]any{"name": process.Name, "startCommand": "node .output/server/index.mjs"})
					}
				}
			} else {
				one.notes = append(one.notes, "package.json has no start script: add a start script or an output directory")
			}
		}
		if one.node != "" {
			choices["buildArgs"] = []map[string]string{{"name": "NODE_VERSION", "value": one.node}}
		}
		if len(choices) > 1 {
			images = append(images, choices)
		}
		break
	}

	if code.Vercel != nil {
		var config map[string]json.RawMessage
		if err := json.Unmarshal([]byte(code.Vercel.Text), &config); err != nil {
			one.notes = append(one.notes, "vercel.json is no valid JSON")
		}
		var crons []struct{ Path, Schedule string }
		_ = json.Unmarshal(config["crons"], &crons)
		for _, cron := range crons {
			one.notes = append(one.notes, fmt.Sprintf("Cron job %s (%s) is not imported", cron.Path, cron.Schedule))
		}
		for _, key := range []string{"redirects", "rewrites", "headers", "routes", "functions", "builds"} {
			if config[key] != nil {
				one.notes = append(one.notes, "vercel.json sets "+key+", which Deployyy does not read")
			}
		}
		for key, setting := range map[string]string{"installCommand": "installCommand", "buildCommand": "buildCommand"} {
			// vercel.json replaces the setting of the project.
			var value string
			if json.Unmarshal(config[key], &value) == nil && value != "" && len(images) > 0 {
				images[0][setting] = value
			}
		}
	}
	for _, entry := range code.Folder.Entries {
		if entry.Name == "api" && project.Framework != "nextjs" {
			one.notes = append(one.notes, "The folder api can hold Vercel Functions, which Deployyy does not run")
		}
		if entry.Name == "vercel.ts" {
			one.notes = append(one.notes, "The import does not read vercel.ts: check its cron jobs, redirects and headers")
		}
	}
	if project.SSOProtection != nil || project.PasswordProtection != nil {
		one.notes = append(one.notes, "Vercel protects the deployments with a sign-in or a password: set the access of the new environments after the import")
	}
	if project.CommandForIgnoringBuildStep != "" {
		one.notes = append(one.notes, "The ignored build step is not imported: each push starts a build")
	}
	slices.Sort(one.notes)

	one.app = map[string]any{"source": source, "previews": true, "mainLevel": "PROD"}
	if len(images) > 0 {
		one.app["images"] = images
	}
	if len(processes) > 0 {
		one.app["processes"] = processes
	}
	return nil
}

// pickConnections matches the console New App behavior: when the recipe
// declares expected gateway entries (such as `storefront` for GraphCommerce),
// an unambiguous same-project match is preselected; in interactive mode the
// person can choose any matching app (same-project first) and an optional
// fallback branch when the target app has multiple lasting branches.
func (one *vercelImport) pickConnections(interactive bool, ask func(huh.Field) error) error {
	if len(one.connectionEntries) == 0 || len(one.connectionOptions) == 0 {
		return nil
	}
	seen := map[string]bool{}
	for _, entryName := range one.connectionEntries {
		matching := []connectionOption{}
		for _, opt := range one.connectionOptions {
			if opt.Entry == entryName && !seen[opt.App.ID] {
				matching = append(matching, opt)
			}
		}
		if len(matching) == 0 {
			continue
		}
		isSame := func(opt connectionOption) bool {
			return one.projectSlug != "" && opt.App.Project.Slug == one.projectSlug
		}
		slices.SortFunc(matching, func(left, right connectionOption) int {
			ls, rs := isSame(left), isSame(right)
			if ls != rs {
				if ls {
					return -1
				}
				return 1
			}
			return strings.Compare(strings.ToLower(left.label(ls)), strings.ToLower(right.label(rs)))
		})
		sameMatches := []connectionOption{}
		for _, opt := range matching {
			if isSame(opt) {
				sameMatches = append(sameMatches, opt)
			}
		}
		selectedID := ""
		if len(sameMatches) == 1 {
			selectedID = sameMatches[0].App.ID
		}
		fallbackBranch := ""
		if interactive {
			options := make([]huh.Option[string], 0, len(matching)+1)
			for _, opt := range matching {
				options = append(options, huh.NewOption(opt.label(isSame(opt)), opt.App.ID))
			}
			options = append(options, huh.NewOption("None", ""))
			title := "Link gateway for " + one.project.Name
			if len(one.connectionEntries) > 1 {
				title = fmt.Sprintf("Link %s gateway for %s", entryName, one.project.Name)
			}
			if err := ask(huh.NewSelect[string]().Title(title).Options(options...).Height(min(len(options), 15) + 1).Value(&selectedID)); err != nil {
				return err
			}
		}
		if selectedID == "" {
			continue
		}
		var chosen connectionOption
		for _, opt := range matching {
			if opt.App.ID == selectedID {
				chosen = opt
				break
			}
		}
		if chosen.App.ID == "" {
			continue
		}
		label := chosen.label(isSame(chosen))
		if interactive && len(chosen.Branches) > 1 {
			defaultLabel := "Default"
			if chosen.DefaultBranch != "" {
				defaultLabel = fmt.Sprintf("Default (%s)", chosen.DefaultBranch)
			}
			branchOptions := make([]huh.Option[string], 0, len(chosen.Branches)+1)
			branchOptions = append(branchOptions, huh.NewOption(defaultLabel, ""))
			for _, branch := range chosen.Branches {
				branchOptions = append(branchOptions, huh.NewOption(branch, branch))
			}
			if err := ask(huh.NewSelect[string]().Title("Fallback branch of " + label).Options(branchOptions...).Height(min(len(branchOptions), 15) + 1).Value(&fallbackBranch)); err != nil {
				return err
			}
		}
		seen[chosen.App.ID] = true
		one.connections = append(one.connections, importedConnection{
			appID:          chosen.App.ID,
			name:           chosen.Name,
			label:          label,
			fallbackBranch: fallbackBranch,
		})
	}
	return nil
}

func (one *vercelImport) print(team string) {
	fmt.Printf("%s\n", one.project.Name)
	if one.project.Link != nil {
		fmt.Printf("  Repository     %s/%s\n", one.project.Link.Org, one.project.Link.Repo)
		if root := one.project.root(); root != "" {
			fmt.Printf("  Root directory %s\n", root)
		}
	}
	if one.slug != "" {
		fmt.Printf("  App            %s/%s/%s\n", team, one.projectSlug, one.slug)
	}
	for _, conn := range one.connections {
		if conn.fallbackBranch != "" {
			fmt.Printf("  Connection     %s (fallback: %s)\n", conn.label, conn.fallbackBranch)
		} else {
			fmt.Printf("  Connection     %s\n", conn.label)
		}
	}
	if one.node != "" {
		fmt.Printf("  Node.js        %s\n", one.node)
	}
	fmt.Printf("  Variables      %d\n", len(one.variables))
	if one.refusal == "" {
		for index, environment := range one.environments {
			fmt.Printf("  %s %s\n", map[bool]string{true: "Production    ", false: "Staging       "}[index == 0], environment.label())
			for _, domain := range environment.domains {
				if domain.redirectTo != "" {
					fmt.Printf("                 %s, redirect to %s\n", domain.host, domain.redirectTo)
				} else {
					fmt.Printf("                 %s\n", domain.host)
				}
			}
		}
	}
	for _, variable := range one.missing {
		fmt.Printf("  Missing value  %s\n", variable.name())
	}
	for _, note := range one.notes {
		fmt.Printf("  Note           %s\n", note)
	}
	if one.refusal != "" {
		fmt.Printf("  Refused        %s\n", one.refusal)
	}
	fmt.Println()
}

// readValues reads each readable value, eight at a time: each read starts the Vercel CLI.
func (one *vercelImport) readValues(ctx context.Context, vercelTeam string) error {
	failures := make([]error, len(one.variables))
	turns := make(chan struct{}, 8)
	var reads sync.WaitGroup
	for index := range one.variables {
		variable := &one.variables[index]
		if variable.address == "" {
			continue
		}
		reads.Go(func() {
			turns <- struct{}{}
			defer func() { <-turns }()
			answer, err := vercelAPI[vercelVariable](ctx, vercelTeam, variable.address)
			if err == nil && !answer.Decrypted && answer.Type != "plain" {
				err = fmt.Errorf("Vercel returns no value of %s", variable.Key)
			}
			variable.Value, failures[index] = answer.Value, err
		})
	}
	reads.Wait()
	return errors.Join(failures...)
}

// create writes the app with its variables and domains, and the project when no project has the slug.
func (one *vercelImport) create(ctx context.Context, team, teamID string) error {
	link := apiOrigin() + "/" + team + "/" + one.projectSlug + "/" + one.slug
	found, err := query[struct {
		Project *struct {
			ID   string
			Apps page[struct{ Slug string }]
		}
	}](ctx, `query ($team: String!, $project: String!, $app: String!) {
  project(team: $team, slug: $project) {
    id
    apps(filter: { slug: $app }, first: 1) { nodes { slug } }
  }
}`, map[string]any{"team": team, "project": one.projectSlug, "app": one.slug})
	if err != nil {
		return err
	}
	if found.Project != nil && len(found.Project.Apps.Nodes) > 0 {
		fmt.Printf("%s exists: %s\n", one.project.Name, link)
		return nil
	}

	variables := []map[string]any{}
	for _, variable := range one.variables {
		value, secret := variable.Value, variable.Type == "sensitive" || variable.Type == "secret" || variable.Visibility == "secret"
		if value == "" {
			// A secret needs a value. An empty value is no secret.
			secret = false
		}
		if !secret {
			// A config value is a template, and Vercel stores plain text.
			value = strings.ReplaceAll(value, "${", `\${`)
		}
		target := map[string]any{"levels": variable.levels}
		if variable.GitBranch != "" {
			target["branch"] = variable.GitBranch
		}
		input := map[string]any{"key": variable.Key, "secret": secret, "value": value, "target": target}
		if variable.Comment != "" {
			input["note"] = variable.Comment
		}
		variables = append(variables, input)
	}
	one.app["slug"], one.app["variables"] = one.slug, variables
	if len(one.connections) > 0 {
		connections := make([]map[string]any, 0, len(one.connections))
		for _, conn := range one.connections {
			item := map[string]any{"appId": conn.appID, "name": conn.name}
			if conn.fallbackBranch != "" {
				item["fallbackBranch"] = conn.fallbackBranch
			}
			connections = append(connections, item)
		}
		one.app["connections"] = connections
	}

	type app struct{ App struct{ ID string } }
	var appID string
	if found.Project == nil {
		created, err := query[struct{ ProjectCreate app }](ctx, `mutation ($input: ProjectCreateInput!) { projectCreate(input: $input) { app { id } } }`,
			map[string]any{"input": map[string]any{"teamId": teamID, "slug": one.projectSlug, "firstApp": one.app, "idempotencyKey": rand.Text()}})
		if err != nil {
			return err
		}
		appID = created.ProjectCreate.App.ID
	} else {
		created, err := query[struct{ AppCreate app }](ctx, `mutation ($input: AppCreateInput!) { appCreate(input: $input) { app { id } } }`,
			map[string]any{"input": map[string]any{"projectId": found.Project.ID, "app": one.app, "idempotencyKey": rand.Text()}})
		if err != nil {
			return err
		}
		appID = created.AppCreate.App.ID
	}
	fmt.Printf("%s: %s/~/setup\n", one.project.Name, link)

	// The app exists: a refused environment or domain stops no other one.
	records := false
	for index, environment := range one.environments {
		if index > 0 {
			fmt.Fprintf(os.Stderr, "Waiting for branch %s\n", environment.branch)
			// The platform reads the branches of a new repository after the create.
			err := waitFor(ctx, func() (bool, error) {
				read, err := query[struct {
					Node *struct {
						EnvironmentCreationOptions struct{ Branches []string }
					}
				}](ctx, `query ($id: ID!) { node(id: $id) { ... on App { environmentCreationOptions { branches } } } }`, map[string]any{"id": appID})
				return err == nil && read.Node != nil && slices.Contains(read.Node.EnvironmentCreationOptions.Branches, environment.branch), err
			})
			if err == nil {
				_, err = query[any](ctx, `mutation ($input: AppEnvironmentCreateInput!) { appEnvironmentCreate(input: $input) { app { id } } }`,
					map[string]any{"input": map[string]any{"appId": appID, "branch": environment.branch, "level": "STAGING"}})
			}
			if errors.Is(err, context.Canceled) {
				return err
			}
			if err != nil {
				fmt.Printf("  Environment %s is not created: %s\n", environment.branch, err)
				continue
			}
			fmt.Printf("  Environment %s: %s/%s\n", environment.branch, link, environment.branch)
		}
		if len(environment.domains) == 0 {
			continue
		}
		records = true
		type entry struct {
			ID            string
			PlatformHosts bool
			Domains       []struct{ ID, Host string }
		}
		var main entry
		err := waitFor(ctx, func() (bool, error) {
			read, err := query[struct {
				Node *struct {
					Environments struct{ Nodes []struct{ Entries []entry } }
				}
			}](ctx, `query ($id: ID!, $branch: String!) { node(id: $id) { ... on App { environments(filter: { branch: $branch }, first: 1) { nodes { entries { id platformHosts } } } } } }`,
				map[string]any{"id": appID, "branch": environment.branch})
			if err != nil || read.Node == nil {
				return false, err
			}
			for _, node := range read.Node.Environments.Nodes {
				for _, one := range node.Entries {
					if one.PlatformHosts {
						main = one
					}
				}
			}
			return main.ID != "", nil
		})
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			for _, domain := range environment.domains {
				fmt.Printf("  Domain %s is not added: %s\n", domain.host, err)
			}
			continue
		}
		ids := map[string]string{}
		for _, domain := range environment.domains {
			if domain.redirectTo != "" && ids[domain.redirectTo] == "" {
				fmt.Printf("  Domain %s is not added: %s is no domain of the environment\n", domain.host, domain.redirectTo)
				continue
			}
			added, err := query[struct{ DomainAdd entry }](ctx, `mutation ($entry: ID!, $host: String!) { domainAdd(entry: $entry, host: $host) { domains { id host } } }`,
				map[string]any{"entry": main.ID, "host": domain.host})
			if err == nil {
				for _, one := range added.DomainAdd.Domains {
					ids[one.Host] = one.ID
				}
				if domain.redirectTo != "" {
					_, err = query[any](ctx, `mutation ($id: ID!, $input: DomainInput!) { domainUpdate(id: $id, input: $input) { id } }`,
						map[string]any{"id": ids[domain.host], "input": map[string]any{"redirectTo": ids[domain.redirectTo]}})
				}
			}
			if err != nil {
				fmt.Printf("  Domain %s is not added: %s\n", domain.host, err)
			}
		}
	}
	if records {
		fmt.Printf("  DNS records: the settings of each environment of %s\n", link)
	}
	return nil
}

// The time between two reads of waitFor. A test sets a shorter time.
var waitStep = 2 * time.Second

// waitFor repeats check until check reports true or fails, for two minutes at most.
func waitFor(ctx context.Context, check func() (bool, error)) error {
	for range 60 {
		if done, err := check(); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(waitStep):
		}
	}
	return errors.New("The platform does not answer yet. Add this part in the console")
}
