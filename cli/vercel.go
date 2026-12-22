package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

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
		Production *struct{ ID string }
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

// What the import makes of one Vercel project.
type vercelImport struct {
	project vercelProject
	// The slugs of the project and the app on Deployyy.
	projectSlug, slug string
	app               map[string]any
	application       string
	// The Node.js major version that production runs on Vercel.
	node      string
	variables []importedVariable
	// The variables without a readable value, one per level that needs a value.
	missing []importedVariable
	domains []string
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
	var create bool
	vercel := &cobra.Command{
		Use:   "vercel [<vercel project>...]",
		Short: "Import Vercel projects",
		Long: `In a terminal, the command asks for the Vercel team, the Deployyy team, the projects and each missing value. Then the command prints what each new app gets and what stays at Vercel, and creates the apps after a confirmation. A flag or a project name answers its question. In a Git repository, the list of projects starts with the projects of that repository.

Without a terminal, such as in a script or a pipe, the command prints that report and creates nothing. Without a project name, the report lists each project of the Vercel team. The report reads no value of a variable.

--create asks no question and creates one app for each named project. With --create, an import with a refusal or a missing value creates nothing.

  repository      A GitHub repository. The Deployyy GitHub App needs access to the repository.
  project, app    The project has the name of the repository, or --project. The app has the name of the Vercel project. Vercel projects of one repository become apps of one project. An app that exists stays as it is.
  application     The product and its version in the code of the production branch of Vercel, such as GraphCommerce 10. Another branch, such as canary, follows the version of its own code.
  build           The install command, the build command, the root directory, the output directory and the Node.js version that production runs on Vercel.
  variables       Production values reach production. Preview values reach staging and previews. Development values reach development. A value of a Git branch reaches that branch. Variables that Vercel projects share are included. Each value is a secret, except a value of the Vercel type "plain".
  domains         The app gets each production domain. The site stays on Vercel until the DNS record of the domain changes: the Domains section of the app settings lists each record. The address on deployyy.app stays the primary domain.

Vercel never returns a variable of the type Secret (Sensitive). A person types these values, or --production-env and --preview-env bring the values from a .env file. The command reads only the missing keys from the files.

The new app runs with the production values while the site is live on Vercel: both use the same databases and services. The import starts no cron job of Vercel.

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
					err := one.readVariables(ctx, vercelTeam, productionValues, previewValues)
					if err == nil {
						err = one.readDomains(ctx, vercelTeam)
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

			blocked, taken := 0, map[string]string{}
			for _, one := range imports {
				if one.project.Link != nil {
					one.projectSlug = cmp.Or(projectSlug, slugOf(one.project.Link.Repo, 38))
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
					lines, values := []string{}, false
					for _, one := range ready {
						lines = append(lines, team+"/"+one.projectSlug+"/"+one.slug)
						values = values || len(one.variables) > 0
					}
					if values {
						lines = append(lines, "", "The new apps use the same databases and services as the sites on Vercel.")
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
							if err := ask(huh.NewInput().Title("Project of " + one.project.Name).Value(&one.projectSlug).Validate(func(name string) error {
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
			for _, level := range []string{"PRODUCTION", "PREVIEW"} {
				reaches := func(variable importedVariable) bool {
					return slices.Contains(variable.levels, "PRODUCTION") == (level == "PRODUCTION")
				}
				if !slices.ContainsFunc(one.missing, reaches) {
					continue
				}
				file, title := "", ".env file of production"
				if level == "PREVIEW" {
					title = ".env file of staging and previews"
				}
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

// name is the key with the levels that the value reaches.
func (variable importedVariable) name() string {
	levels := []string{}
	for _, level := range variable.levels {
		levels = append(levels, levelNames[level])
	}
	return variable.Key + " (" + strings.Join(levels, ", ") + ")"
}

// readVariables lists the variables of the project and the shared variables that reach the project, without the values.
func (one *vercelImport) readVariables(ctx context.Context, vercelTeam string, production, preview map[string]string) error {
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
	add := func(variable vercelVariable, address string) {
		if variable.Type == "system" {
			return
		}
		if len(variable.CustomEnvironmentIDs) > 0 {
			custom = append(custom, variable.Key)
		}
		if variable.EdgeConfigID != "" || variable.ContentHint != nil && strings.HasPrefix(variable.ContentHint.Type, "blob-") {
			atVercel = append(atVercel, variable.Key)
		}
		levels := []string{}
		for _, target := range variable.Target {
			levels = append(levels, map[string][]string{"production": {"PRODUCTION"}, "preview": {"STAGING", "PREVIEW"}, "development": {"DEVELOPMENT"}}[target]...)
		}
		if variable.GitBranch != "" {
			levels = slices.DeleteFunc(levels, func(level string) bool { return level != "STAGING" && level != "PREVIEW" })
		} else {
			levels = slices.DeleteFunc(levels, func(level string) bool { return slices.Contains(covered[variable.Key], level) })
			covered[variable.Key] = append(covered[variable.Key], levels...)
		}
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
			filled := importedVariable{variable, "", reached}
			switch {
			case variable.GitBranch != "":
				one.notes = append(one.notes, fmt.Sprintf("%s of branch %s is a Secret: add the value after the import", variable.Key, variable.GitBranch))
			case group.values == nil:
				one.notes = append(one.notes, fmt.Sprintf("%s of development is a Secret: add the value after the import", variable.Key))
			case group.values[variable.Key] == "":
				one.missing = append(one.missing, filled)
			default:
				filled.Value = group.values[variable.Key]
				one.variables = append(one.variables, filled)
			}
		}
	}
	for _, variable := range own.Envs {
		add(variable, "/v1/projects/"+one.project.ID+"/env/"+variable.ID)
	}
	for _, variable := range shared.Data {
		add(variable, "/v1/env/"+variable.ID)
	}
	if len(custom) > 0 {
		one.notes = append(one.notes, "The values of custom environments are not imported: "+strings.Join(custom, ", "))
	}
	if len(atVercel) > 0 {
		one.notes = append(one.notes, "The data of Vercel Blob and Edge Config stays at Vercel, and the app keeps reading that data: "+strings.Join(atVercel, ", "))
	}
	return nil
}

// readDomains lists the production domains of the project.
func (one *vercelImport) readDomains(ctx context.Context, vercelTeam string) error {
	for until := ""; ; {
		listed, err := vercelAPI[struct {
			Domains []struct {
				Name, Redirect, GitBranch, CustomEnvironmentID string
				Verified                                       bool
			}
			Pagination struct{ Next json.Number }
		}](ctx, vercelTeam, "/v9/projects/"+one.project.ID+"/domains?limit=100"+until)
		if err != nil {
			return err
		}
		for _, domain := range listed.Domains {
			switch {
			case strings.HasSuffix(domain.Name, ".vercel.app"):
			case domain.Redirect != "":
				one.notes = append(one.notes, fmt.Sprintf("Domain %s redirects to %s: add the redirect after the import", domain.Name, domain.Redirect))
			case domain.GitBranch != "" || domain.CustomEnvironmentID != "":
				one.notes = append(one.notes, fmt.Sprintf("Domain %s belongs to %s: add the domain after the import", domain.Name, map[bool]string{true: "branch " + domain.GitBranch, false: "a custom environment"}[domain.GitBranch != ""]))
			case !domain.Verified:
				one.notes = append(one.notes, fmt.Sprintf("Domain %s is not verified at Vercel and is not imported", domain.Name))
			default:
				one.domains = append(one.domains, domain.Name)
			}
		}
		if listed.Pagination.Next == "" {
			return nil
		}
		until = "&until=" + listed.Pagination.Next.String()
	}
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
	repository, branch, root := project.Link.Org+"/"+project.Link.Repo, cmp.Or(project.Link.ProductionBranch, "main"), project.root()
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
				Application                                               *struct{ Name string }
				Folder                                                    *struct{ Entries []struct{ Name string } }
				Package, Vercel, ConfigJS, ConfigMJS, ConfigTS, ConfigMTS *blob
			}
		}
	}](ctx, `query ($repository: String!, $branch: String!, $root: String!, $folder: String!, $package: String!, $vercel: String!, $js: String!, $mjs: String!, $ts: String!, $mts: String!) {
  viewer {
    githubRepository(nameWithOwner: $repository) {
      application(rootDirectory: $root, branch: $branch) { name }
      folder: object(expression: $folder) { ... on GitHub_Tree { entries { name } } }
      package: object(expression: $package) { ... on GitHub_Blob { text } }
      vercel: object(expression: $vercel) { ... on GitHub_Blob { text } }
      configJS: object(expression: $js) { ... on GitHub_Blob { text } }
      configMJS: object(expression: $mjs) { ... on GitHub_Blob { text } }
      configTS: object(expression: $ts) { ... on GitHub_Blob { text } }
      configMTS: object(expression: $mts) { ... on GitHub_Blob { text } }
    }
  }
}`, map[string]any{"repository": repository, "branch": branch, "root": root, "folder": at(""), "package": at("package.json"), "vercel": at("vercel.json"), "js": at("next.config.js"), "mjs": at("next.config.mjs"), "ts": at("next.config.ts"), "mts": at("next.config.mts")})
	if err != nil {
		one.refusal = "The code of " + repository + " is not readable: " + err.Error()
		return nil
	}
	if read.Viewer == nil || read.Viewer.GitHubRepository == nil {
		one.refusal = "Deployyy has no access to " + repository + ". Connect GitHub in the account settings and install https://github.com/apps/deployyy-platform/installations/new"
		return nil
	}
	code := read.Viewer.GitHubRepository
	if code.Folder == nil {
		one.refusal = "Branch " + branch + " of " + repository + " does not exist"
		if root != "" {
			one.refusal = "Folder " + root + " does not exist on branch " + branch + " of " + repository
		}
		return nil
	}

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
			}
		}
	}](ctx, `query ($team: ID!, $source: AppSourceInput!) {
  node(id: $team) {
    ... on Team {
      appCreationOptions(source: $source) {
        recipe { name displayName }
        images { name traits staticOutput }
        processes { name kind traits }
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
	// The application names the release line of the code, such as GraphCommerce 10.
	one.application = options.Node.AppCreationOptions.Recipe.DisplayName
	if code.Application != nil {
		one.application = code.Application.Name
	}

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

func (one *vercelImport) print(team string) {
	fmt.Printf("%s\n", one.project.Name)
	if one.project.Link != nil {
		fmt.Printf("  Repository     %s/%s\n", one.project.Link.Org, one.project.Link.Repo)
		if one.project.Link.ProductionBranch != "" {
			fmt.Printf("  Branch         %s (production)\n", one.project.Link.ProductionBranch)
		}
		if root := one.project.root(); root != "" {
			fmt.Printf("  Root directory %s\n", root)
		}
	}
	if one.slug != "" {
		fmt.Printf("  App            %s/%s/%s\n", team, one.projectSlug, one.slug)
	}
	if one.application != "" {
		fmt.Printf("  Application    %s\n", one.application)
	}
	if one.node != "" {
		fmt.Printf("  Node.js        %s\n", one.node)
	}
	fmt.Printf("  Variables      %d\n", len(one.variables))
	for _, domain := range one.domains {
		fmt.Printf("  Domain         %s\n", domain)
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
		value, secret := variable.Value, variable.Type != "plain"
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

	// The app exists: a refused domain stops no other domain.
	for _, domain := range one.domains {
		if _, err := query[any](ctx, `mutation ($input: DomainTemplateAddInput!) { domainTemplateAdd(input: $input) { domainTemplate { id } } }`,
			map[string]any{"input": map[string]any{"appId": appID, "host": domain, "levels": []string{"PRODUCTION"}}}); err != nil {
			fmt.Printf("  Domain %s is not added: %s\n", domain, err)
		}
	}
	if len(one.domains) > 0 {
		fmt.Printf("  DNS records: %s/~/settings\n", link)
	}
	return nil
}
