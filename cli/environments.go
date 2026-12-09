package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

// The page size of each list. A longer list fails, so the command never prints a part of a list as the whole list.
const environmentsPage = 500

type page[Node any] struct {
	PageInfo struct{ HasNextPage bool }
	Nodes    []Node
}

func environmentsCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "environments [<team>[/<project>[/<app>]]]",
		Short: "List the environments, with the path that shell, logs and database import take",
		Long:  "Prints one line per environment that you can reach, below the team, the project or the app of the argument: the path <team>/<project>/<app>/<branch>, the level, the state and the address.\n\nA sleeping preview wakes at the first request to its address. A request without text/html in Accept waits up to 8 seconds, and then gets a 503 with Retry-After until the preview is awake.",
		Example: `  deployyy environments
  deployyy environments acme/shop`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			var scope []string
			if len(args) == 1 {
				scope = strings.Split(args[0], "/")
				if len(scope) > 3 || slices.Contains(scope, "") {
					return errors.New("Name the scope as <team>, <team>/<project> or <team>/<project>/<app>")
				}
			}
			slug := func(at int) any {
				if at < len(scope) {
					return scope[at]
				}
				return nil
			}
			found, err := query[struct {
				Viewer *struct {
					Teams page[struct {
						Slug     string
						Projects page[struct {
							Slug string
							Apps page[struct {
								Slug         string
								Environments page[struct {
									Branch, Level string
									Status        *struct{ Phase, URL string }
								}]
							}]
						}]
					}]
				}
			}](command.Context(), `query ($first: Int!, $team: String, $project: String, $app: String) {
  viewer {
    teams(filter: { slug: $team }, first: $first) {
      pageInfo { hasNextPage }
      nodes {
        slug
        projects(filter: { slug: $project, state: ACTIVE }, first: $first, includeShared: true) {
          pageInfo { hasNextPage }
          nodes {
            slug
            apps(filter: { slug: $app }, first: $first) {
              pageInfo { hasNextPage }
              nodes {
                slug
                environments(first: $first) {
                  pageInfo { hasNextPage }
                  nodes {
                    branch
                    level
                    status {
                      phase
                      url
                    }
                  }
                }
              }
            }
          }
        }
      }
    }
  }
}`, map[string]any{"first": environmentsPage, "team": slug(0), "project": slug(1), "app": slug(2)})
			if err != nil {
				return err
			}
			if found.Viewer == nil {
				return fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
			}
			tooLong := func(holder, items, narrow string) error {
				return fmt.Errorf("%s has more than %d %s. Name %s", holder, environmentsPage, items, narrow)
			}
			if found.Viewer.Teams.PageInfo.HasNextPage {
				return tooLong("Your account", "teams", "a team")
			}
			table := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			printed := 0
			for _, team := range found.Viewer.Teams.Nodes {
				if team.Projects.PageInfo.HasNextPage {
					return tooLong(team.Slug, "projects", "a project")
				}
				for _, project := range team.Projects.Nodes {
					if project.Apps.PageInfo.HasNextPage {
						return tooLong(team.Slug+"/"+project.Slug, "apps", "an app")
					}
					for _, app := range project.Apps.Nodes {
						if app.Environments.PageInfo.HasNextPage {
							return tooLong(team.Slug+"/"+project.Slug+"/"+app.Slug, "environments", "the environment")
						}
						for _, environment := range app.Environments.Nodes {
							level := map[string]string{"PROD": "production", "STAGING": "staging", "EPHEMERAL": "preview"}[environment.Level]
							state, address := "", ""
							if environment.Status != nil {
								state, address = strings.ToLower(strings.ReplaceAll(environment.Status.Phase, "_", " ")), environment.Status.URL
							}
							fmt.Fprintf(table, "%s/%s/%s/%s\t%s\t%s\t%s\n", team.Slug, project.Slug, app.Slug, environment.Branch, cmp.Or(level, strings.ToLower(environment.Level)), state, address)
							printed++
						}
					}
				}
			}
			if printed == 0 {
				if len(args) == 1 {
					return fmt.Errorf("No environment below %s", args[0])
				}
				return errors.New("No environment")
			}
			return table.Flush()
		},
	}
}
