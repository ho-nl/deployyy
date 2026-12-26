package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

func inferServiceRole(engine string) string {
	lower := strings.ToLower(engine)
	switch {
	case strings.HasPrefix(lower, "storage"):
		return "STORAGE"
	case strings.HasPrefix(lower, "database"), strings.HasPrefix(lower, "postgres"), strings.HasPrefix(lower, "mariadb"), strings.HasPrefix(lower, "mysql"), strings.HasPrefix(lower, "mongodb"):
		return "DATABASE"
	case strings.HasPrefix(lower, "search"), strings.HasPrefix(lower, "opensearch"), strings.HasPrefix(lower, "elasticsearch"):
		return "SEARCH"
	case strings.HasPrefix(lower, "queue"), strings.HasPrefix(lower, "rabbitmq"):
		return "QUEUE"
	case strings.HasPrefix(lower, "cache"), strings.HasPrefix(lower, "redis"), strings.HasPrefix(lower, "valkey"):
		return "CACHE"
	default:
		return ""
	}
}

func parseServiceFlag(spec string) (map[string]any, error) {
	parts := strings.Split(spec, ":")
	if len(parts) < 2 || len(parts) > 3 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" {
		return nil, fmt.Errorf("Service %q must be written as name:engine or name:engine:role (such as media:storage-s3)", spec)
	}
	item := map[string]any{
		"name":   strings.TrimSpace(parts[0]),
		"engine": strings.TrimSpace(parts[1]),
	}
	role := ""
	if len(parts) == 3 {
		role = strings.ToUpper(strings.TrimSpace(parts[2]))
	} else {
		role = inferServiceRole(parts[1])
	}
	if role != "" {
		item["role"] = role
	}
	return item, nil
}

func buildFirstAppInput(appSlug, repo, branch, rootDir, level string, services []string, variables []string) (map[string]any, error) {
	if repo == "" {
		return nil, errors.New("--repo <owner/name> is required")
	}
	importSource := map[string]any{"repository": repo}
	if branch != "" {
		importSource["branch"] = branch
	}
	if rootDir != "" {
		importSource["rootDirectory"] = rootDir
	}
	app := map[string]any{
		"slug":   appSlug,
		"source": map[string]any{"import": importSource},
	}
	if level != "" {
		upper := strings.ToUpper(level)
		if upper == "PRODUCTION" {
			upper = "PROD"
		}
		if upper != "PROD" && upper != "STAGING" {
			return nil, fmt.Errorf("Unknown level %q. Use prod or staging", level)
		}
		app["mainLevel"] = upper
	}
	if len(services) > 0 {
		list := make([]map[string]any, 0, len(services))
		for _, spec := range services {
			item, err := parseServiceFlag(spec)
			if err != nil {
				return nil, err
			}
			list = append(list, item)
		}
		app["services"] = list
	}
	if len(variables) > 0 {
		list := make([]map[string]any, 0, len(variables))
		for _, pair := range variables {
			key, val, ok := strings.Cut(pair, "=")
			if !ok || strings.TrimSpace(key) == "" {
				return nil, fmt.Errorf("Variable %q must be written as KEY=VALUE", pair)
			}
			list = append(list, map[string]any{
				"key":    key,
				"secret": false,
				"value":  val,
				"target": map[string]any{"levels": []string{"PRODUCTION", "STAGING", "PREVIEW", "DEVELOPMENT"}},
			})
		}
		app["variables"] = list
	}
	return app, nil
}

func updateAppAddressStem(ctx context.Context, appID, stem string) (string, []string, error) {
	updated, err := query[struct {
		AppUpdate struct {
			App struct {
				AddressStem        string
				FormerAddressStems []string
			}
		}
	}](ctx, `mutation ($input: AppUpdateInput!) {
  appUpdate(input: $input) {
    app {
      addressStem
      formerAddressStems
    }
  }
}`, map[string]any{
		"input": map[string]any{
			"appId":    appID,
			"settings": map[string]any{"addressStem": stem},
		},
	})
	if err != nil {
		return "", nil, err
	}
	return updated.AppUpdate.App.AddressStem, updated.AppUpdate.App.FormerAddressStems, nil
}

func projectCommand() *cobra.Command {
	project := &cobra.Command{
		Use:   "project",
		Short: "Create and manage projects",
		Long:  "Creates projects and their first app from an existing GitHub repository.",
	}

	var appSlug, repo, branch, rootDir, stem, level, displayName string
	var services, variables []string
	create := &cobra.Command{
		Use:   "create <team>/<project>",
		Short: "Create a project and its first app from a GitHub repository",
		Long:  "Creates a new project and its first app in <team>, importing code from --repo. Optionally attaches services such as --service media:storage-s3 and customizes the public address stem with --stem.",
		Example: `  deployyy project create acme/viewer --repo acme/viewer --service media:storage-s3 --stem viewer
  deployyy project create acme/shop --app web --repo acme/shop --root-directory apps/web`,
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			parts := strings.Split(args[0], "/")
			if len(parts) != 2 || slices.Contains(parts, "") {
				return errors.New("Name the project as <team>/<project>")
			}
			teamSlug, projectSlug := parts[0], parts[1]
			if appSlug == "" {
				appSlug = projectSlug
			}
			firstApp, err := buildFirstAppInput(appSlug, repo, branch, rootDir, level, services, variables)
			if err != nil {
				return err
			}
			found, err := query[struct {
				Viewer *struct {
					Teams struct {
						Nodes []struct{ ID string }
					}
				}
			}](ctx, `query ($team: String!) { viewer { teams(filter: { slug: $team }) { nodes { id } } } }`, map[string]any{"team": teamSlug})
			if err != nil {
				return err
			}
			if found.Viewer == nil {
				return fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
			}
			if len(found.Viewer.Teams.Nodes) == 0 {
				return fmt.Errorf("Team %s was not found", teamSlug)
			}
			input := map[string]any{
				"teamId":         found.Viewer.Teams.Nodes[0].ID,
				"slug":           projectSlug,
				"firstApp":       firstApp,
				"idempotencyKey": rand.Text(),
			}
			if displayName != "" {
				input["displayName"] = displayName
			}
			created, err := query[struct {
				ProjectCreate struct {
					Project struct{ ID, Slug string }
					App     struct{ ID, Slug string }
				}
			}](ctx, `mutation ($input: ProjectCreateInput!) {
  projectCreate(input: $input) {
    project { id slug }
    app { id slug }
  }
}`, map[string]any{"input": input})
			if err != nil {
				return err
			}
			appID := created.ProjectCreate.App.ID
			if stem != "" {
				if _, _, err := updateAppAddressStem(ctx, appID, stem); err != nil {
					return fmt.Errorf("Created %s/%s/%s, but updating --stem failed: %w", teamSlug, projectSlug, appSlug, err)
				}
			}
			fmt.Printf("Created %s/%s/%s (%s/%s/%s/%s/~/setup)\n", teamSlug, projectSlug, appSlug, apiOrigin(), teamSlug, projectSlug, appSlug)
			return nil
		},
	}
	create.Flags().StringVar(&appSlug, "app", "", "slug of the first app (defaults to the project slug)")
	create.Flags().StringVar(&repo, "repo", "", "GitHub repository to import as owner/name")
	create.Flags().StringVar(&branch, "branch", "", "main branch of the repository")
	create.Flags().StringVar(&rootDir, "root-directory", "", "subfolder in the repository that holds the app")
	create.Flags().StringArrayVar(&services, "service", nil, "service to attach as name:engine or name:engine:role (such as media:storage-s3)")
	create.Flags().StringVar(&stem, "stem", "", "custom public address stem under deployyy.app")
	create.Flags().StringVar(&level, "level", "", "level of the main environment (prod or staging)")
	create.Flags().StringVar(&displayName, "display-name", "", "display name of the project")
	create.Flags().StringArrayVarP(&variables, "variable", "v", nil, "initial config variable as KEY=VALUE")
	_ = create.MarkFlagRequired("repo")

	project.AddCommand(create)
	return project
}

func appCommand() *cobra.Command {
	app := &cobra.Command{
		Use:   "app",
		Short: "Create and configure apps",
		Long:  "Creates apps in a project and updates common app settings such as the public address stem.",
	}

	var repo, branch, rootDir, stem, level string
	var services, variables []string
	create := &cobra.Command{
		Use:     "create <team>/<project>/<app>",
		Short:   "Create an app in an existing project from a GitHub repository",
		Long:    "Creates a new app inside <team>/<project>, importing code from --repo. Optionally attaches services such as --service media:storage-s3 and customizes the public address stem with --stem.",
		Example: `  deployyy app create acme/shop/storefront --repo acme/storefront --service media:storage-s3 --stem shop-front`,
		Args:    cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			parts := strings.Split(args[0], "/")
			if len(parts) != 3 || slices.Contains(parts, "") {
				return errors.New("Name the app as <team>/<project>/<app>")
			}
			teamSlug, projectSlug, appSlug := parts[0], parts[1], parts[2]
			appInput, err := buildFirstAppInput(appSlug, repo, branch, rootDir, level, services, variables)
			if err != nil {
				return err
			}
			found, err := query[struct {
				Viewer *struct {
					Teams struct {
						Nodes []struct {
							Projects struct {
								Nodes []struct{ ID string }
							}
						}
					}
				}
			}](ctx, `query ($team: String!, $project: String!) {
  viewer {
    teams(filter: { slug: $team }) {
      nodes {
        projects(filter: { slug: $project, state: ACTIVE }, first: 1, includeShared: true) {
          nodes { id }
        }
      }
    }
  }
}`, map[string]any{"team": teamSlug, "project": projectSlug})
			if err != nil {
				return err
			}
			if found.Viewer == nil {
				return fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
			}
			if len(found.Viewer.Teams.Nodes) == 0 {
				return fmt.Errorf("Team %s was not found", teamSlug)
			}
			if len(found.Viewer.Teams.Nodes[0].Projects.Nodes) == 0 {
				return fmt.Errorf("Project %s/%s was not found", teamSlug, projectSlug)
			}
			projectID := found.Viewer.Teams.Nodes[0].Projects.Nodes[0].ID
			created, err := query[struct {
				AppCreate struct {
					App struct{ ID, Slug string }
				}
			}](ctx, `mutation ($input: AppCreateInput!) {
  appCreate(input: $input) {
    app { id slug }
  }
}`, map[string]any{
				"input": map[string]any{
					"projectId":      projectID,
					"app":            appInput,
					"idempotencyKey": rand.Text(),
				},
			})
			if err != nil {
				return err
			}
			if stem != "" {
				if _, _, err := updateAppAddressStem(ctx, created.AppCreate.App.ID, stem); err != nil {
					return fmt.Errorf("Created %s, but updating --stem failed: %w", args[0], err)
				}
			}
			fmt.Printf("Created %s (%s/%s/~/setup)\n", args[0], apiOrigin(), args[0])
			return nil
		},
	}
	create.Flags().StringVar(&repo, "repo", "", "GitHub repository to import as owner/name")
	create.Flags().StringVar(&branch, "branch", "", "main branch of the repository")
	create.Flags().StringVar(&rootDir, "root-directory", "", "subfolder in the repository that holds the app")
	create.Flags().StringArrayVar(&services, "service", nil, "service to attach as name:engine or name:engine:role (such as media:storage-s3)")
	create.Flags().StringVar(&stem, "stem", "", "custom public address stem under deployyy.app")
	create.Flags().StringVar(&level, "level", "", "level of the main environment (prod or staging)")
	create.Flags().StringArrayVarP(&variables, "variable", "v", nil, "initial config variable as KEY=VALUE")
	_ = create.MarkFlagRequired("repo")

	address := &cobra.Command{
		Use:     "address <team>/<project>/<app> <stem>",
		Short:   "Set the public deployyy.app address stem of an app",
		Long:    "Updates the addressStem of <team>/<project>/<app> so its environments serve under <stem>.deployyy.app while previous address stems keep serving.",
		Example: `  deployyy app address acme/viewer/viewer rtxpt`,
		Args:    cobra.ExactArgs(2),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			parts := strings.Split(args[0], "/")
			if len(parts) != 3 || slices.Contains(parts, "") {
				return errors.New("Name the app as <team>/<project>/<app>")
			}
			found, err := query[struct {
				Viewer *struct {
					Teams struct {
						Nodes []struct {
							Projects struct {
								Nodes []struct {
									Apps struct {
										Nodes []struct{ ID string }
									}
								}
							}
						}
					}
				}
			}](ctx, `query ($team: String!, $project: String!, $app: String!) {
  viewer {
    teams(filter: { slug: $team }) {
      nodes {
        projects(filter: { slug: $project, state: ACTIVE }, first: 1, includeShared: true) {
          nodes {
            apps(filter: { slug: $app }, first: 1) {
              nodes { id }
            }
          }
        }
      }
    }
  }
}`, map[string]any{"team": parts[0], "project": parts[1], "app": parts[2]})
			if err != nil {
				return err
			}
			if found.Viewer == nil {
				return fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
			}
			if len(found.Viewer.Teams.Nodes) == 0 {
				return fmt.Errorf("Team %s was not found", parts[0])
			}
			if len(found.Viewer.Teams.Nodes[0].Projects.Nodes) == 0 {
				return fmt.Errorf("Project %s/%s was not found", parts[0], parts[1])
			}
			if len(found.Viewer.Teams.Nodes[0].Projects.Nodes[0].Apps.Nodes) == 0 {
				return fmt.Errorf("App %s was not found", args[0])
			}
			appID := found.Viewer.Teams.Nodes[0].Projects.Nodes[0].Apps.Nodes[0].ID
			updatedStem, former, err := updateAppAddressStem(ctx, appID, args[1])
			if err != nil {
				return err
			}
			fmt.Printf("Address stem: %s (https://%s.deployyy.app)\n", updatedStem, updatedStem)
			if len(former) > 0 {
				fmt.Printf("Former stems still serving: %s\n", strings.Join(former, ", "))
			}
			return nil
		},
	}

	app.AddCommand(create, address)
	return app
}
