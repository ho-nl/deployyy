package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func databaseCommand() *cobra.Command {
	database := &cobra.Command{Use: "database", Short: "The database of an environment", Long: "The database of an environment. deployyy shell runs a database client in the environment, such as mysql or n98-magerun2 db:query in a Magento environment."}
	var environment, name, service string
	var running, noSnapshot, freeze bool
	var variables []string
	load := &cobra.Command{
		Use:   "import <file>",
		Short: "Import a database file into an environment",
		Long: `Imports a .sql.gz file into the database service of an environment and follows the import until it ends. A local file is uploaded to the folder imports of the Files area first. Any other argument names a stored file of the Files area by its path.

Without --into-running, the import fills a new database server, checks it and switches to it: the result equals the file, and the previous server is the rollback.

With --into-running, the import loads into the running database server: each database of the file is replaced, and each other database stays. A snapshot of the database disk before the load is the rollback. A file without database names loads into --database, or into the main database of the app.

Each --variable is a value of the data of the file, such as the MAGENTO_CRYPT_KEY of the current server: one per variable of the recipe with an import label (Environment.importVariables). A variable without a value keeps the value of the environment. The import refuses a variable that the environment holds no value of and that the request does not bring.

The CLI prints the address of the import in the console, each step of the import and each sentence of a step that waits, such as an owner approval. An import that waits for an approval prints the command that approves it. The command exits with 1 when the import fails.`,
		Example: `  deployyy database import shops.sql.gz --environment acme/shop/laravel/preview-1 --into-running
  deployyy database import imports/shop_9999.sql.gz --environment acme/shop/laravel/main --into-running --database shop_9999
  deployyy database import shop.sql.gz --environment acme/shop/magento/main -v MAGENTO_CRYPT_KEY=<key of the current server>`,
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			if !running && (name != "" || noSnapshot) {
				return errors.New("--database and --no-snapshot take --into-running")
			}
			values := []map[string]string{}
			for _, variable := range variables {
				key, value, found := strings.Cut(variable, "=")
				if !found {
					return fmt.Errorf("Variable %q has no value. Write NAME=value", variable)
				}
				values = append(values, map[string]string{"key": key, "value": value})
			}
			target, err := findEnvironment(ctx, environment)
			if err != nil {
				return err
			}
			databases := []string{}
			for _, one := range target.Status.Services {
				if one.Kind == "DATABASE" {
					databases = append(databases, one.Name)
				}
			}
			switch {
			case service != "" && !slices.Contains(databases, service):
				return fmt.Errorf("Environment %s has no database service %s", environment, service)
			case service == "" && len(databases) == 0:
				return fmt.Errorf("Environment %s runs no database to import into", environment)
			case service == "" && len(databases) > 1:
				return fmt.Errorf("Environment %s has the database services %s. Name one with --service", environment, strings.Join(databases, ", "))
			case service == "":
				service = databases[0]
			}
			fileID := ""
			if info, err := os.Stat(args[0]); err == nil && info.Mode().IsRegular() {
				if fileID, err = uploadFile(ctx, target.ProjectID, args[0], path.Join("imports", filepath.Base(args[0]))); err != nil {
					return err
				}
			} else if fileID, err = storedFile(ctx, target.ProjectID, args[0]); err != nil {
				return err
			}
			input := map[string]any{"environmentId": target.ID, "service": service, "file": fileID, "freeze": freeze, "variables": values, "idempotencyKey": rand.Text()}
			if running {
				input["into"] = "RUNNING"
				if name != "" {
					input["database"] = name
				}
				if noSnapshot {
					input["snapshot"] = false
				}
			}
			created, err := query[struct {
				DatabaseImport struct{ Change struct{ ID string } }
			}](ctx, `mutation ($input: DatabaseImportInput!) {
  databaseImport(input: $input) {
    change {
      id
    }
  }
}`, map[string]any{"input": input})
			if err != nil {
				return err
			}
			return followImport(ctx, environment, created.DatabaseImport.Change.ID)
		},
	}
	load.Flags().StringVar(&environment, "environment", "", "the environment as <team>/<project>/<app>/<branch>")
	load.Flags().StringVar(&service, "service", "", "the database service of an environment with several, such as db")
	load.Flags().BoolVar(&running, "into-running", false, "load into the running database server")
	load.Flags().StringVar(&name, "database", "", "the database that a file without database names loads into")
	load.Flags().BoolVar(&noSnapshot, "no-snapshot", false, "load without the snapshot of the database disk before the load; nothing undoes the import then")
	load.Flags().BoolVar(&freeze, "freeze", false, "stop the processes and show the maintenance page while the data moves")
	load.Flags().StringArrayVarP(&variables, "variable", "v", nil, "a value of the data of the file as NAME=value, such as MAGENTO_CRYPT_KEY")
	_ = load.MarkFlagRequired("environment")
	database.AddCommand(load)
	return database
}

// An environment, as an import reads it.
type importTarget struct {
	ID        string
	Level     string
	ProjectID string `json:"-"`
	Status    struct {
		Services []struct{ Kind, Name string }
	}
}

// Returns the environment <team>/<project>/<app>/<branch>.
func findEnvironment(ctx context.Context, name string) (importTarget, error) {
	scope := strings.SplitN(name, "/", 4)
	if len(scope) != 4 {
		return importTarget{}, errors.New("Name the environment as <team>/<project>/<app>/<branch>")
	}
	found, err := query[struct {
		Viewer *struct {
			Teams struct {
				Nodes []struct {
					Projects struct {
						Nodes []struct {
							ID   string
							Apps struct {
								Nodes []struct {
									Environments struct{ Nodes []importTarget }
								}
							}
						}
					}
				}
			}
		}
	}](ctx, `query ($team: String!, $project: String!, $app: String!, $branch: String!) {
  viewer {
    teams(filter: { slug: $team }) {
      nodes {
        projects(filter: { slug: $project, state: ACTIVE }, first: 1, includeShared: true) {
          nodes {
            id
            apps(filter: { slug: $app }, first: 1) {
              nodes {
                environments(filter: { branch: $branch }, first: 1) {
                  nodes {
                    id
                    level
                    status {
                      services {
                        kind
                        name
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
  }
}`, map[string]any{"team": scope[0], "project": scope[1], "app": scope[2], "branch": scope[3]})
	if err != nil {
		return importTarget{}, err
	}
	if found.Viewer == nil {
		return importTarget{}, fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
	}
	teams := found.Viewer.Teams.Nodes
	if len(teams) == 0 || len(teams[0].Projects.Nodes) == 0 || len(teams[0].Projects.Nodes[0].Apps.Nodes) == 0 ||
		len(teams[0].Projects.Nodes[0].Apps.Nodes[0].Environments.Nodes) == 0 {
		return importTarget{}, fmt.Errorf("No environment %s", name)
	}
	project := teams[0].Projects.Nodes[0]
	target := project.Apps.Nodes[0].Environments.Nodes[0]
	target.ProjectID = project.ID
	return target, nil
}

// Returns the ID of the stored file with the path name in the Files area of the project.
func storedFile(ctx context.Context, projectID, name string) (string, error) {
	folder := path.Dir(name)
	if folder == "." {
		folder = ""
	}
	listed, err := query[struct {
		Node *struct {
			Files *struct {
				Nodes []struct {
					ID, FileName string
					Status       *struct{ Phase string }
				}
			}
		}
	}](ctx, `query ($id: ID!, $folder: String) {
  node(id: $id) {
    ... on Project {
      files(folder: $folder, first: 500) {
        nodes {
          id
          fileName
          status {
            phase
          }
        }
      }
    }
  }
}`, map[string]any{"id": projectID, "folder": folder})
	if err != nil {
		return "", err
	}
	if listed.Node != nil && listed.Node.Files != nil {
		for _, file := range listed.Node.Files.Nodes {
			if file.FileName == name && file.Status != nil && file.Status.Phase == "Ready" {
				return file.ID, nil
			}
		}
	}
	return "", fmt.Errorf("%s is no local file and no stored file of the Files area", name)
}

// changeLink is the address of the change in the console, on the Changes page of the environment <team>/<project>/<app>/<branch>.
func changeLink(environment, changeID string) string {
	return apiOrigin() + "/" + environment + "/~/changes?change=" + url.QueryEscape(changeID)
}

// Prints the console address of the import, each new sentence of the import and of each step that runs or waits until the import ends, and how to approve the switch.
func followImport(ctx context.Context, environment, changeID string) error {
	said, asked := "", false
	steps := map[string]string{}
	fmt.Fprintf(os.Stderr, "Import: %s\n", changeLink(environment, changeID))
	for {
		read, err := query[struct {
			Node *struct {
				State, Message string
				Steps          []struct {
					Name, State string
					Detail      *string
					Activity    *struct {
						Done, Of int64
						Unit     string
					}
				}
				Actions *struct {
					Approve struct{ Allowed bool }
				}
			}
		}](ctx, `query ($id: ID!) {
  node(id: $id) {
    ... on DatabaseImportChange {
      state
      message
      steps {
        name
        state
        detail
        ... on WorkStep {
          activity {
            done
            of
            unit
          }
        }
      }
      actions {
        approve {
          allowed
        }
      }
    }
  }
}`, map[string]any{"id": changeID})
		if err != nil {
			return err
		}
		if read.Node == nil || read.Node.State == "" {
			return errors.New("The import is gone")
		}
		change := read.Node
		line := change.Message
		for _, step := range change.Steps {
			if step.State == "RUNNING" && step.Activity != nil && step.Activity.Of > 0 && step.Activity.Unit != "steps" {
				line += fmt.Sprintf(" %d%% of %d %s.", min(step.Activity.Done*100/step.Activity.Of, 100), step.Activity.Of, step.Activity.Unit)
			}
		}
		if line != said {
			said = line
			fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().UTC().Format(time.RFC3339), line)
		}
		// A step that waits names what it waits for, such as an approval.
		for _, step := range change.Steps {
			if step.Detail == nil || step.State != "RUNNING" && step.State != "WAITING" {
				continue
			}
			if detail := strings.ReplaceAll(*step.Detail, "**", ""); detail != steps[step.Name] && detail != line {
				steps[step.Name] = detail
				fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().UTC().Format(time.RFC3339), detail)
			}
		}
		if change.Actions != nil && change.Actions.Approve.Allowed && !asked {
			asked = true
			fmt.Fprintf(os.Stderr, "The import waits for an approval. Approve it in the console, or run:\n\n  deployyy graphql 'mutation ($input: ChangeApproveInput!) { changeApprove(input: $input) { changes { __typename } } }' -v 'input={\"ids\":[\"%s\"]}'\n\n", changeID)
		}
		switch {
		case change.State == "SUCCEEDED":
			fmt.Println(change.Message)
			return nil
		case slices.Contains([]string{"FAILED", "CANCELLED", "REFUSED", "STOPPED"}, change.State):
			return errors.New(change.Message)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * pollEvery):
		}
	}
}
