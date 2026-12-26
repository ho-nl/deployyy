package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

type statusChange struct {
	TypeName string `json:"__typename"`
	ID       string
	State    string
	Waiting  bool
	Trigger  string
	Message  string
	Reason   *string
	SHA      string
	Deploy   *struct{ SHA string }
	Actions  *struct {
		Approve struct{ Allowed bool }
	}
}

func (c statusChange) kindLabel() string {
	name := strings.TrimSuffix(c.TypeName, "Change")
	if name == "" {
		return "change"
	}
	return strings.ToLower(name)
}

func (c statusChange) commit() string {
	sha := c.SHA
	if sha == "" && c.Deploy != nil {
		sha = c.Deploy.SHA
	}
	if len(sha) > 7 {
		sha = sha[:7]
	}
	return sha
}

func (c statusChange) active() bool {
	return c.State == "QUEUED" || c.State == "WAITING" || c.State == "RUNNING"
}

func (c statusChange) failed() bool {
	return slices.Contains([]string{"FAILED", "CANCELLED", "REFUSED", "STOPPED"}, c.State)
}

type environmentStatusRead struct {
	ID      string
	Branch  string
	Level   string
	Status  *struct{ Phase, URL string }
	Changes []statusChange
}

func readEnvironmentStatus(ctx context.Context, path string) (environmentStatusRead, error) {
	scope := strings.SplitN(path, "/", 4)
	if len(scope) != 4 || slices.Contains(scope, "") {
		return environmentStatusRead{}, errors.New("Name the environment as <team>/<project>/<app>/<branch>")
	}
	found, err := query[struct {
		Viewer *struct {
			Teams struct {
				Nodes []struct {
					Projects struct {
						Nodes []struct {
							Apps struct {
								Nodes []struct {
									Environments struct {
										Nodes []struct {
											ID         string
											Branch     string
											Level      string
											Status     *struct{ Phase, URL string }
											AllChanges struct{ Nodes []statusChange }
										}
									}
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
            apps(filter: { slug: $app }, first: 1) {
              nodes {
                environments(filter: { branch: $branch }, first: 1) {
                  nodes {
                    id
                    branch
                    level
                    status {
                      phase
                      url
                    }
                    allChanges(first: 10, orderBy: { field: CREATED_AT, direction: DESC }) {
                      nodes {
                        __typename
                        ... on Change {
                          id
                          state
                          waiting
                          trigger
                          message
                          reason
                        }
                        ... on DeploymentChange {
                          deploy {
                            sha
                          }
                          actions {
                            approve {
                              allowed
                            }
                          }
                        }
                        ... on SetupChange {
                          actions {
                            approve {
                              allowed
                            }
                          }
                        }
                        ... on BuildChange {
                          sha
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
  }
}`, map[string]any{"team": scope[0], "project": scope[1], "app": scope[2], "branch": scope[3]})
	if err != nil {
		return environmentStatusRead{}, err
	}
	if found.Viewer == nil {
		return environmentStatusRead{}, fmt.Errorf("Not signed in at %s. Run: deployyy login", apiOrigin())
	}
	if len(found.Viewer.Teams.Nodes) == 0 {
		return environmentStatusRead{}, fmt.Errorf("Team %s was not found", scope[0])
	}
	projects := found.Viewer.Teams.Nodes[0].Projects.Nodes
	if len(projects) == 0 {
		return environmentStatusRead{}, fmt.Errorf("Project %s/%s was not found", scope[0], scope[1])
	}
	apps := projects[0].Apps.Nodes
	if len(apps) == 0 {
		return environmentStatusRead{}, fmt.Errorf("App %s/%s/%s was not found", scope[0], scope[1], scope[2])
	}
	envs := apps[0].Environments.Nodes
	if len(envs) == 0 {
		return environmentStatusRead{}, fmt.Errorf("Environment %s was not found", path)
	}
	env := envs[0]
	return environmentStatusRead{
		ID:      env.ID,
		Branch:  env.Branch,
		Level:   env.Level,
		Status:  env.Status,
		Changes: env.AllChanges.Nodes,
	}, nil
}

func statusCommand() *cobra.Command {
	var wait bool
	var timeout time.Duration
	var commit string
	command := &cobra.Command{
		Use:   "status <team>/<project>/<app>/<branch>",
		Short: "Show the status and recent changes of an environment",
		Long:  "Shows the phase, address and recent builds, setups and deployments of an environment.\n\nWith --wait, watches until all active changes finish (and if a build just succeeded, waits briefly for its deployment to start and finish). Prints state transitions to standard error and exits with 1 when the latest change fails.",
		Example: `  deployyy status acme/shop/web/main
  deployyy status acme/shop/web/main --wait
  deployyy status acme/shop/web/main --wait --commit e5f4ee8`,
		Args: cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			if wait && timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			path := args[0]
			if !wait {
				env, err := readEnvironmentStatus(ctx, path)
				if err != nil {
					return err
				}
				return printEnvironmentStatus(path, env)
			}

			said := map[string]string{}
			asked := map[string]bool{}
			commit = strings.ToLower(strings.TrimSpace(commit))
			sawBuildFor := ""
			afterBuildPolls := 0

			for {
				env, err := readEnvironmentStatus(ctx, path)
				if err != nil {
					return err
				}
				var active []statusChange
				for _, c := range env.Changes {
					if c.active() {
						active = append(active, c)
						if c.TypeName == "BuildChange" && c.commit() != "" {
							sawBuildFor = c.commit()
						}
					}
					key := c.State + ":" + c.Message
					if c.active() && said[c.ID] != key {
						said[c.ID] = key
						sha := ""
						if s := c.commit(); s != "" {
							sha = " (" + s + ")"
						}
						fmt.Fprintf(os.Stderr, "%s %s%s: %s — %s\n", time.Now().UTC().Format(time.RFC3339), c.kindLabel(), sha, strings.ToLower(c.State), c.Message)
					}
					if c.Waiting && c.Actions != nil && c.Actions.Approve.Allowed && !asked[c.ID] {
						asked[c.ID] = true
						fmt.Fprintf(os.Stderr, "Change waits for approval. Approve it in the console, or run:\n\n  deployyy graphql 'mutation ($input: ChangeApproveInput!) { changeApprove(input: $input) { changes { __typename } } }' -v 'input={\"ids\":[\"%s\"]}'\n\n", c.ID)
					}
				}

				if len(active) == 0 {
					// If waiting for a specific commit, wait until a DeploymentChange or SetupChange for that commit has run, or a BuildChange for it failed.
					if commit != "" {
						var matchedBuild *statusChange
						var matchedDeploy *statusChange
						for i := range env.Changes {
							c := &env.Changes[i]
							if sha := strings.ToLower(c.commit()); sha != "" && (strings.HasPrefix(sha, commit) || strings.HasPrefix(commit, sha)) {
								if c.TypeName == "BuildChange" && matchedBuild == nil {
									matchedBuild = c
								}
								if (c.TypeName == "DeploymentChange" || c.TypeName == "SetupChange") && matchedDeploy == nil {
									matchedDeploy = c
								}
							}
						}
						if matchedDeploy != nil {
							_ = printEnvironmentStatus(path, env)
							if matchedDeploy.failed() {
								return fmt.Errorf("%s failed: %s", matchedDeploy.kindLabel(), matchedDeploy.Message)
							}
							return nil
						}
						if matchedBuild != nil && matchedBuild.failed() {
							_ = printEnvironmentStatus(path, env)
							return fmt.Errorf("build failed: %s", matchedBuild.Message)
						}
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-time.After(2 * pollEvery):
						}
						continue
					}

					// If a build we watched just succeeded and no deployment has appeared yet, wait a couple of polls for the triggered deployment.
					if sawBuildFor != "" && afterBuildPolls < 3 {
						hasDeploy := slices.ContainsFunc(env.Changes, func(c statusChange) bool {
							return (c.TypeName == "DeploymentChange" || c.TypeName == "SetupChange") && c.commit() == sawBuildFor
						})
						if !hasDeploy {
							afterBuildPolls++
							select {
							case <-ctx.Done():
								return ctx.Err()
							case <-time.After(2 * pollEvery):
							}
							continue
						}
					}

					if err := printEnvironmentStatus(path, env); err != nil {
						return err
					}
					for _, c := range env.Changes {
						if c.State == "REPLACED" {
							continue
						}
						if c.failed() {
							return fmt.Errorf("%s %s: %s", c.kindLabel(), strings.ToLower(c.State), c.Message)
						}
						break
					}
					return nil
				}

				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * pollEvery):
				}
			}
		},
	}
	command.Flags().BoolVar(&wait, "wait", false, "wait until active builds, setups and deployments finish")
	command.Flags().DurationVar(&timeout, "timeout", 15*time.Minute, "maximum time to wait with --wait (0 for no limit)")
	command.Flags().StringVar(&commit, "commit", "", "with --wait, wait until a deployment for this commit SHA finishes")
	return command
}

func printEnvironmentStatus(path string, env environmentStatusRead) error {
	level := map[string]string{"PROD": "production", "STAGING": "staging", "EPHEMERAL": "preview"}[env.Level]
	phase, address := "", ""
	if env.Status != nil {
		phase = strings.ToLower(strings.ReplaceAll(env.Status.Phase, "_", " "))
		address = env.Status.URL
	}
	fmt.Printf("%s\t%s\t%s\t%s\n", path, cmp.Or(level, strings.ToLower(env.Level)), phase, address)
	if len(env.Changes) == 0 {
		return nil
	}
	table := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "KIND\tSTATE\tCOMMIT\tMESSAGE\tREASON")
	for _, c := range env.Changes {
		reason := ""
		if c.Reason != nil {
			reason = *c.Reason
			if len(reason) > 72 {
				reason = reason[:69] + "..."
			}
		}
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", c.kindLabel(), strings.ToLower(c.State), c.commit(), c.Message, reason)
	}
	return table.Flush()
}
