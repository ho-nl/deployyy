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
	"golang.org/x/term"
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

When the import asks for the values of the imported data, the CLI sends each --variable that it asks for, and asks for each other value on the terminal.

The CLI prints the address of the import in the console, each step of the import and each sentence of a step that waits, such as an owner approval. An import that waits for an approval prints the command that approves it. The command exits with 1 when the import fails.`,
		Example: `  deployyy database import shops.sql.gz --environment acme/shop/laravel/preview-1 --into-running
  deployyy database import imports/shop_9999.sql.gz --environment acme/shop/laravel/main --into-running --database shop_9999`,
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			if !running && (name != "" || noSnapshot) {
				return errors.New("--database and --no-snapshot take --into-running")
			}
			values := map[string]string{}
			for _, variable := range variables {
				key, value, found := strings.Cut(variable, "=")
				if !found {
					return fmt.Errorf("Variable %q has no value. Write NAME=value", variable)
				}
				values[key] = value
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
			input := map[string]any{"environmentId": target.ID, "service": service, "file": fileID, "freeze": freeze, "idempotencyKey": rand.Text()}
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
			return followImport(ctx, environment, created.DatabaseImport.Change.ID, values)
		},
	}
	load.Flags().StringVar(&environment, "environment", "", "the environment as <team>/<project>/<app>/<branch>")
	load.Flags().StringVar(&service, "service", "", "the database service of an environment with several, such as db")
	load.Flags().BoolVar(&running, "into-running", false, "load into the running database server")
	load.Flags().StringVar(&name, "database", "", "the database that a file without database names loads into")
	load.Flags().BoolVar(&noSnapshot, "no-snapshot", false, "load without the snapshot of the database disk before the load; nothing undoes the import then")
	load.Flags().BoolVar(&freeze, "freeze", false, "stop the processes and show the maintenance page while the data moves")
	load.Flags().StringArrayVarP(&variables, "variable", "v", nil, "a value of the imported data as NAME=value, such as APP_KEY")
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

// The keys of the answer of `changeAnswer` for the credential fields of an INPUT step, with the question on a terminal.
var answerFields = map[string]struct{ key, label string }{
	"USERNAME":        {"username", "Database user"},
	"PASSWORD":        {"password", "Database password"},
	"SSH_PRIVATE_KEY": {"sshPrivateKey", "SSH private key"},
	"SSH_KNOWN_HOSTS": {"sshKnownHosts", "SSH known hosts"},
	"ACCESS_KEY":      {"accessKey", "Access key"},
	"SECRET_KEY":      {"secretKey", "Secret key"},
}

// What an INPUT step asks for.
type stepInput struct {
	Fields []struct {
		Field    string
		Required bool
		Saved    *bool
	}
	Variables []struct {
		Name, Label string
		Saved       *bool
	}
}

// Answers the INPUT step of change: each value of values that the step asks for, and each other value that it needs from the terminal.
func answerInput(ctx context.Context, changeID string, input stepInput, values map[string]string) error {
	ask := func(name, label string) (string, error) {
		if value, given := values[name]; given {
			return value, nil
		}
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return "", fmt.Errorf("The import asks for %s. Set it with -v %s=value", label, name)
		}
		fmt.Fprintf(os.Stderr, "%s: ", label)
		value, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		return string(value), err
	}
	answer := map[string]any{}
	for _, field := range input.Fields {
		known, listed := answerFields[field.Field]
		if !listed || !field.Required || field.Saved != nil && *field.Saved {
			continue
		}
		value, err := ask(field.Field, known.label)
		if err != nil {
			return err
		}
		answer[known.key] = value
	}
	answered := []map[string]string{}
	for _, variable := range input.Variables {
		if variable.Saved != nil && *variable.Saved {
			continue
		}
		value, err := ask(variable.Name, variable.Label)
		if err != nil {
			return err
		}
		answered = append(answered, map[string]string{"name": variable.Name, "value": value})
	}
	answer["variables"] = answered
	_, err := query[struct{}](ctx, `mutation ($input: ChangeAnswerInput!) {
  changeAnswer(input: $input) {
    clientMutationId
  }
}`, map[string]any{"input": map[string]any{"id": changeID, "input": answer}})
	return err
}

// changeLink is the address of the change in the console, on the Changes page of the environment <team>/<project>/<app>/<branch>.
func changeLink(environment, changeID string) string {
	return apiOrigin() + "/" + environment + "/~/changes?change=" + url.QueryEscape(changeID)
}

// Prints the console address of the import, each new sentence of the import and of each step that runs or waits until the import ends, answers its INPUT step, and prints how to approve the switch.
func followImport(ctx context.Context, environment, changeID string, values map[string]string) error {
	said, asked, answered := "", false, false
	steps := map[string]string{}
	fmt.Fprintf(os.Stderr, "Import: %s\n", changeLink(environment, changeID))
	for {
		read, err := query[struct {
			Node *struct {
				Status *struct {
					Phase, Message string
					Steps          []struct {
						Kind, Name string
						Sentence   string
						StartedAt  *string
						FinishedAt *string
						Activity   *struct {
							Done, Of int64
							Unit     string
						}
						Input *stepInput
					}
				}
				Actions *struct {
					Approve struct{ Allowed bool }
					Answer  struct{ Allowed bool }
				}
			}
		}](ctx, `query ($id: ID!) {
  node(id: $id) {
    ... on DatabaseImport {
      status {
        phase
        message
        ... on DatabaseImportStatus {
          steps {
            kind
            name
            sentence
            startedAt
            finishedAt
            activity {
              done
              of
              unit
            }
            input {
              fields {
                field
                required
                saved
              }
              variables {
                name
                label
                saved
              }
            }
          }
        }
      }
      actions {
        approve {
          allowed
        }
        answer {
          allowed
        }
      }
    }
  }
}`, map[string]any{"id": changeID})
		if err != nil {
			return err
		}
		if read.Node == nil || read.Node.Status == nil {
			return errors.New("The import is gone")
		}
		status := read.Node.Status
		line := status.Message
		for _, step := range status.Steps {
			if status.Phase == "RUNNING" && step.FinishedAt == nil && step.Activity != nil && step.Activity.Of > 0 && step.Activity.Unit != "steps" {
				line += fmt.Sprintf(" %d%% of %d %s.", min(step.Activity.Done*100/step.Activity.Of, 100), step.Activity.Of, step.Activity.Unit)
			}
		}
		if line != said {
			said = line
			fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().UTC().Format(time.RFC3339), line)
		}
		// A step that waits names who acts, such as an owner who approves the load.
		for _, step := range status.Steps {
			sentence := strings.ReplaceAll(step.Sentence, "**", "")
			if step.StartedAt != nil && step.FinishedAt == nil && sentence != "" && sentence != steps[step.Name] && sentence != line {
				steps[step.Name] = sentence
				fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().UTC().Format(time.RFC3339), sentence)
			}
		}
		for _, step := range status.Steps {
			if step.Kind == "INPUT" && step.StartedAt != nil && step.FinishedAt == nil && step.Input != nil && !answered && read.Node.Actions != nil && read.Node.Actions.Answer.Allowed {
				if err := answerInput(ctx, changeID, *step.Input, values); err != nil {
					return err
				}
				answered = true
			}
		}
		if read.Node.Actions != nil && read.Node.Actions.Approve.Allowed && !asked {
			asked = true
			fmt.Fprintf(os.Stderr, "The import waits for an approval. Approve it in the console, or run:\n\n  deployyy graphql 'mutation ($input: ChangeApproveInput!) { changeApprove(input: $input) { changes { __typename } } }' -v 'input={\"ids\":[\"%s\"]}'\n\n", changeID)
		}
		switch {
		case status.Phase == "SUCCEEDED":
			fmt.Println(status.Message)
			return nil
		case slices.Contains([]string{"FAILED", "CANCELLED", "REFUSED", "STOPPED"}, status.Phase):
			return errors.New(status.Message)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * pollEvery):
		}
	}
}
