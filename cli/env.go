package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

type variableRow struct {
	ID       string
	Key      string
	Secret   bool
	HasValue bool
	Value    *string
	Provider struct {
		TypeName   string `json:"__typename"`
		Name       string
		Connection string
		Step       string
		Service    *struct{ Name string }
	}
	Target struct {
		Projects []struct{ ID string }
		Apps     []struct{ ID string }
		Levels   []string
		Branches []string
		Phases   []string
	}
}

func (v variableRow) providerLabel() string {
	switch v.Provider.TypeName {
	case "StoredValue":
		return "stored"
	case "ServiceValue":
		if v.Provider.Service != nil && v.Provider.Service.Name != "" {
			return "service:" + v.Provider.Service.Name
		}
		return "service"
	case "RecipeValue":
		return "recipe"
	case "PlatformValue":
		return "platform"
	case "ConnectionValue":
		if v.Provider.Connection != "" {
			return "connection:" + v.Provider.Connection
		}
		return "connection"
	case "StepValue":
		if v.Provider.Step != "" {
			return "step:" + v.Provider.Step
		}
		return "step"
	default:
		return strings.ToLower(v.Provider.TypeName)
	}
}

type variableScopeInfo struct {
	TeamID        string
	ProjectID     string
	AppID         string
	EnvironmentID string
	Level         string
	Branch        string
	Variables     []variableRow
}

const variableSelection = `
  id
  key
  secret
  hasValue
  value
  provider {
    __typename
    ... on ServiceValue { service { name } }
    ... on PlatformValue { name }
    ... on ConnectionValue { connection }
    ... on StepValue { step }
  }
  target {
    projects { id }
    apps { id }
    levels
    branches
    phases
  }
`

func resolveVariableScope(ctx context.Context, path string) (variableScopeInfo, error) {
	parts := strings.Split(path, "/")
	if len(parts) < 1 || len(parts) > 4 || slices.Contains(parts, "") {
		return variableScopeInfo{}, errors.New("Name the scope as <team>, <team>/<project>, <team>/<project>/<app> or <team>/<project>/<app>/<branch>")
	}
	switch len(parts) {
	case 1:
		found, err := query[struct {
			Viewer *struct {
				Teams struct {
					Nodes []struct {
						ID        string
						Variables []variableRow
					}
				}
			}
		}](ctx, `query ($team: String!) { viewer { teams(filter: { slug: $team }) { nodes { id variables {`+variableSelection+`} } } } }`, map[string]any{"team": parts[0]})
		if err != nil {
			return variableScopeInfo{}, err
		}
		if found.Viewer == nil {
			return variableScopeInfo{}, fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
		}
		if len(found.Viewer.Teams.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("Team %s was not found", parts[0])
		}
		t := found.Viewer.Teams.Nodes[0]
		return variableScopeInfo{TeamID: t.ID, Variables: t.Variables}, nil
	case 2:
		found, err := query[struct {
			Viewer *struct {
				Teams struct {
					Nodes []struct {
						ID       string
						Projects struct {
							Nodes []struct {
								ID        string
								Variables []variableRow
							}
						}
					}
				}
			}
		}](ctx, `query ($team: String!, $project: String!) { viewer { teams(filter: { slug: $team }) { nodes { id projects(filter: { slug: $project, state: ACTIVE }, first: 1, includeShared: true) { nodes { id variables {`+variableSelection+`} } } } } } }`, map[string]any{"team": parts[0], "project": parts[1]})
		if err != nil {
			return variableScopeInfo{}, err
		}
		if found.Viewer == nil {
			return variableScopeInfo{}, fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
		}
		if len(found.Viewer.Teams.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("Team %s was not found", parts[0])
		}
		t := found.Viewer.Teams.Nodes[0]
		if len(t.Projects.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("Project %s/%s was not found", parts[0], parts[1])
		}
		p := t.Projects.Nodes[0]
		return variableScopeInfo{TeamID: t.ID, ProjectID: p.ID, Variables: p.Variables}, nil
	case 3:
		found, err := query[struct {
			Viewer *struct {
				Teams struct {
					Nodes []struct {
						ID       string
						Projects struct {
							Nodes []struct {
								ID   string
								Apps struct {
									Nodes []struct {
										ID        string
										Variables []variableRow
									}
								}
							}
						}
					}
				}
			}
		}](ctx, `query ($team: String!, $project: String!, $app: String!) { viewer { teams(filter: { slug: $team }) { nodes { id projects(filter: { slug: $project, state: ACTIVE }, first: 1, includeShared: true) { nodes { id apps(filter: { slug: $app }, first: 1) { nodes { id variables {`+variableSelection+`} } } } } } } } }`, map[string]any{"team": parts[0], "project": parts[1], "app": parts[2]})
		if err != nil {
			return variableScopeInfo{}, err
		}
		if found.Viewer == nil {
			return variableScopeInfo{}, fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
		}
		if len(found.Viewer.Teams.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("Team %s was not found", parts[0])
		}
		t := found.Viewer.Teams.Nodes[0]
		if len(t.Projects.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("Project %s/%s was not found", parts[0], parts[1])
		}
		p := t.Projects.Nodes[0]
		if len(p.Apps.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("App %s/%s/%s was not found", parts[0], parts[1], parts[2])
		}
		a := p.Apps.Nodes[0]
		return variableScopeInfo{TeamID: t.ID, ProjectID: p.ID, AppID: a.ID, Variables: a.Variables}, nil
	default:
		found, err := query[struct {
			Viewer *struct {
				Teams struct {
					Nodes []struct {
						ID       string
						Projects struct {
							Nodes []struct {
								ID   string
								Apps struct {
									Nodes []struct {
										ID           string
										Environments struct {
											Nodes []struct {
												ID        string
												Branch    string
												Level     string
												Variables []variableRow
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}](ctx, `query ($team: String!, $project: String!, $app: String!, $branch: String!) { viewer { teams(filter: { slug: $team }) { nodes { id projects(filter: { slug: $project, state: ACTIVE }, first: 1, includeShared: true) { nodes { id apps(filter: { slug: $app }, first: 1) { nodes { id environments(filter: { branch: $branch }, first: 1) { nodes { id branch level variables {`+variableSelection+`} } } } } } } } } } }`, map[string]any{"team": parts[0], "project": parts[1], "app": parts[2], "branch": parts[3]})
		if err != nil {
			return variableScopeInfo{}, err
		}
		if found.Viewer == nil {
			return variableScopeInfo{}, fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
		}
		if len(found.Viewer.Teams.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("Team %s was not found", parts[0])
		}
		t := found.Viewer.Teams.Nodes[0]
		if len(t.Projects.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("Project %s/%s was not found", parts[0], parts[1])
		}
		p := t.Projects.Nodes[0]
		if len(p.Apps.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("App %s/%s/%s was not found", parts[0], parts[1], parts[2])
		}
		a := p.Apps.Nodes[0]
		if len(a.Environments.Nodes) == 0 {
			return variableScopeInfo{}, fmt.Errorf("Environment %s was not found", path)
		}
		e := a.Environments.Nodes[0]
		return variableScopeInfo{
			TeamID:        t.ID,
			ProjectID:     p.ID,
			AppID:         a.ID,
			EnvironmentID: e.ID,
			Level:         e.Level,
			Branch:        e.Branch,
			Variables:     e.Variables,
		}, nil
	}
}

func envLevelToVariableLevel(level string) string {
	switch strings.ToUpper(level) {
	case "PROD", "PRODUCTION":
		return "PRODUCTION"
	case "STAGING":
		return "STAGING"
	case "EPHEMERAL", "PREVIEW":
		return "PREVIEW"
	case "DEVELOPMENT", "DEV":
		return "DEVELOPMENT"
	default:
		return strings.ToUpper(level)
	}
}

func envCommand() *cobra.Command {
	env := &cobra.Command{
		Use:   "env",
		Short: "List, set or remove environment variables",
		Long:  "Reads and writes variables of a team, project, app or environment without needing GraphQL IDs or input types.",
	}

	var all bool
	list := &cobra.Command{
		Use:   "list <scope>",
		Short: "List the variables of a team, project, app or environment",
		Long:  "Prints the variables visible at <team>, <team>/<project>, <team>/<project>/<app> or <team>/<project>/<app>/<branch>, including stored variables, recipe defaults and service outputs (with secret names shown and values redacted). Platform DEPLOYYY_* variables are hidden unless --all is passed.",
		Example: `  deployyy env list acme/shop/web/main
  deployyy env list acme/shop/web --all`,
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			scope, err := resolveVariableScope(command.Context(), args[0])
			if err != nil {
				return err
			}
			table := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(table, "KEY\tSECRET\tVALUE\tPROVIDER\tPHASES")
			for _, v := range scope.Variables {
				if !all && v.Provider.TypeName == "PlatformValue" {
					continue
				}
				secret := "no"
				val := ""
				if v.Secret {
					secret = "yes"
					if v.HasValue {
						val = "(secret)"
					} else {
						val = "(unset)"
					}
				} else if v.Value != nil {
					val = *v.Value
				} else if !v.HasValue {
					val = "(unset)"
				}
				phases := "build,runtime"
				if len(v.Target.Phases) > 0 {
					lower := make([]string, len(v.Target.Phases))
					for i, p := range v.Target.Phases {
						lower[i] = strings.ToLower(p)
					}
					phases = strings.Join(lower, ",")
				}
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", v.Key, secret, val, v.providerLabel(), phases)
			}
			return table.Flush()
		},
	}
	list.Flags().BoolVar(&all, "all", false, "include platform variables (DEPLOYYY_*)")

	var secret bool
	var levels []string
	var phases []string
	var note string
	set := &cobra.Command{
		Use:   "set <scope> KEY=VALUE [KEY=VALUE ...]",
		Short: "Create or update variables at a team, project, app or environment",
		Long:  "Creates or updates one or more stored variables at <team>, <team>/<project>, <team>/<project>/<app> or <team>/<project>/<app>/<branch>. Use KEY=- to read the value from standard input.",
		Example: `  deployyy env set acme/shop/web/main UPLOAD_API_TOKEN=secret123 --secret
  deployyy env set acme/shop/web API_BASE=https://api.example.com --level production --level staging
  printf '%s' "$TOKEN" | deployyy env set acme/shop/web/main API_TOKEN=- --secret`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			scope, err := resolveVariableScope(ctx, args[0])
			if err != nil {
				return err
			}
			targetLevels := []string{}
			for _, l := range levels {
				mapped := envLevelToVariableLevel(l)
				if !slices.Contains([]string{"PRODUCTION", "STAGING", "PREVIEW", "DEVELOPMENT"}, mapped) {
					return fmt.Errorf("Unknown level %q. Use production, staging, preview or development", l)
				}
				targetLevels = append(targetLevels, mapped)
			}
			if len(targetLevels) == 0 {
				if scope.Level != "" {
					targetLevels = []string{envLevelToVariableLevel(scope.Level)}
				} else {
					targetLevels = []string{"PRODUCTION", "STAGING", "PREVIEW", "DEVELOPMENT"}
				}
			}

			var targetPhases []string
			for _, p := range phases {
				upper := strings.ToUpper(p)
				if upper != "BUILD" && upper != "RUNTIME" {
					return fmt.Errorf("Unknown phase %q. Use build or runtime", p)
				}
				targetPhases = append(targetPhases, upper)
			}

			target := map[string]any{"levels": targetLevels}
			if scope.ProjectID == "" {
				target["team"] = scope.TeamID
				target["projects"] = []string{}
			} else {
				target["projects"] = []string{scope.ProjectID}
			}
			if scope.AppID != "" {
				target["apps"] = []string{scope.AppID}
			}
			if scope.Branch != "" && envLevelToVariableLevel(scope.Level) != "PRODUCTION" {
				target["branch"] = scope.Branch
			}

			stdinRead := false
			var stdinVal string
			for _, pair := range args[1:] {
				key, value, found := strings.Cut(pair, "=")
				if !found || strings.TrimSpace(key) == "" {
					return fmt.Errorf("Variable %q must be written as KEY=VALUE", pair)
				}
				if value == "-" {
					if stdinRead {
						return errors.New("Only one variable can read its value from standard input")
					}
					raw, err := io.ReadAll(os.Stdin)
					if err != nil {
						return err
					}
					stdinVal = strings.TrimRight(string(raw), "\r\n")
					stdinRead = true
					value = stdinVal
				}
				input := map[string]any{
					"key":    key,
					"secret": secret,
					"value":  value,
					"target": target,
				}
				if len(targetPhases) > 0 {
					input["phases"] = targetPhases
				}
				if note != "" {
					input["note"] = note
				}

				existingID := findMatchingStoredVariable(scope.Variables, key, scope)
				if existingID != "" {
					_, err = query[struct {
						VariableUpdate struct{ ID string }
					}](ctx, `mutation ($id: ID!, $input: VariableInput!) { variableUpdate(id: $id, input: $input) { id } }`,
						map[string]any{"id": existingID, "input": input})
					if err != nil {
						return err
					}
					fmt.Printf("Updated %s\n", key)
				} else {
					_, err = query[struct {
						VariableCreate struct{ ID string }
					}](ctx, `mutation ($input: VariableInput!) { variableCreate(input: $input) { id } }`,
						map[string]any{"input": input})
					if err != nil {
						return err
					}
					fmt.Printf("Created %s\n", key)
				}
			}
			return nil
		},
	}
	set.Flags().BoolVar(&secret, "secret", false, "store the variable as a secret")
	set.Flags().StringArrayVar(&levels, "level", nil, "environment levels that receive the variable (production, staging, preview, development)")
	set.Flags().StringArrayVar(&phases, "phase", nil, "phases that receive the variable (build, runtime); default both")
	set.Flags().StringVar(&note, "note", "", "optional note describing the variable")

	rm := &cobra.Command{
		Use:     "rm <scope> KEY [KEY ...]",
		Short:   "Remove stored variables from a team, project, app or environment",
		Long:    "Deletes one or more stored variables matching KEY at <team>, <team>/<project>, <team>/<project>/<app> or <team>/<project>/<app>/<branch>.",
		Example: `  deployyy env rm acme/shop/web/main UPLOAD_API_TOKEN`,
		Args:    cobra.MinimumNArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			scope, err := resolveVariableScope(ctx, args[0])
			if err != nil {
				return err
			}
			for _, key := range args[1:] {
				id := findMatchingStoredVariable(scope.Variables, key, scope)
				if id == "" {
					return fmt.Errorf("Stored variable %q was not found at %s", key, args[0])
				}
				_, err = query[struct {
					VariableDelete string
				}](ctx, `mutation ($id: ID!) { variableDelete(id: $id) }`, map[string]any{"id": id})
				if err != nil {
					return err
				}
				fmt.Printf("Removed %s\n", key)
			}
			return nil
		},
	}

	env.AddCommand(list, set, rm)
	return env
}

func findMatchingStoredVariable(rows []variableRow, key string, scope variableScopeInfo) string {
	for _, row := range rows {
		if row.Key != key || row.Provider.TypeName != "StoredValue" {
			continue
		}
		if scope.AppID != "" && len(row.Target.Apps) == 1 && row.Target.Apps[0].ID == scope.AppID {
			if scope.Branch == "" || slices.Contains(row.Target.Branches, scope.Branch) || envLevelToVariableLevel(scope.Level) == "PRODUCTION" {
				return row.ID
			}
		}
		if scope.AppID == "" && scope.ProjectID != "" && len(row.Target.Projects) == 1 && row.Target.Projects[0].ID == scope.ProjectID && len(row.Target.Apps) == 0 {
			return row.ID
		}
		if scope.ProjectID == "" && len(row.Target.Projects) == 0 {
			return row.ID
		}
	}
	return ""
}
