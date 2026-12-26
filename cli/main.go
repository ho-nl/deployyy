package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// The release workflow sets the tag of the release.
var version = "dev"

func main() {
	enableTerminalANSI()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := rootCommand().ExecuteContext(ctx)
	stop()
	startUpdate()
	if errors.Is(err, context.Canceled) {
		os.Exit(130)
	}
	if status := exitStatus(0); errors.As(err, &status) {
		os.Exit(int(status))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// The exit status of a script that `shell` ran.
type exitStatus int

func (status exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(status)) }

func rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "deployyy",
		Short: "Deployyy from the terminal",
		Long: `Deployyy from the terminal. Each command calls the GraphQL API of Deployyy, so a script or an agent can run each step.

  deployyy login                                sign in through the browser
  deployyy environments [<team>[/<project>]]    the path <team>/<project>/<app>/<branch> of each environment
  deployyy status <path> [--wait]               phase, address and active builds or deployments of an environment
  deployyy env list|set|rm <scope>              variables of a team, project, app or environment
  deployyy project create <team>/<project>      create a project and its first app from a repository
  deployyy app create|address                   create an app or set its deployyy.app address stem
  deployyy shell <path>                         a shell, or the commands on standard input
  deployyy tunnel <path> [service]              a local TCP tunnel to a database or other service
  deployyy logs <path>                          the log lines of an environment, or of each environment below a scope
  deployyy files upload|download|ls --project   the files of a project
  deployyy database import --environment        a database file into an environment
  deployyy import vercel                        Vercel projects as apps
  deployyy graphql [--sdl [Type]]               each other read, write or compact schema inspection of the API

Variables:
  DEPLOYYY_TOKEN   an access token that the CLI sends in place of the saved sign-in
  DEPLOYYY_API     the origin of another console, such as http://localhost:3000

Each command starts deployyy update in the background, at most one time each day.`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(
		loginCommand(),
		logoutCommand(),
		graphqlCommand(),
		environmentsCommand(),
		statusCommand(),
		envCommand(),
		projectCommand(),
		appCommand(),
		shellCommand(),
		tunnelCommand(),
		logsCommand(),
		filesCommand(),
		databaseCommand(),
		importCommand(),
		updateCommand(),
	)
	return root
}

func graphqlCommand() *cobra.Command {
	var variables []string
	var file string
	var sdl bool
	var idempotencyKey string
	command := &cobra.Command{
		Use:   "graphql [document]",
		Short: "Run a GraphQL query, mutation or subscription, or print compact SDL",
		Long: `Runs a GraphQL document on the API and prints the data and the errors of the response as JSON. The command exits with 1 when the response has errors. A subscription prints each event as one line until the stream ends or Ctrl-C. Without an argument, the document comes from standard input, or from --file (-f).

Mutations automatically send a generated Idempotency-Key HTTP header unless --idempotency-key is set, so idempotent writes work without adding idempotencyKey to the input.

With --sdl, prints compact GraphQL SDL from introspection for the whole schema or for the named types (such as Mutation or AppSettingsInput).

On Windows PowerShell 5.1, double quotes inside single-quoted native arguments are stripped. Pass the document via standard input (@' ... '@ | deployyy graphql) or --file (-f) instead.`,
		Example: `  deployyy graphql '{ viewer { teams { nodes { slug } } } }'
  deployyy graphql --sdl Mutation AppSettingsInput
  deployyy graphql 'query ($team: String!) { viewer { teams(filter: { slug: $team }) { nodes { id } } } }' -v team=acme
  deployyy graphql -f query.graphql -v 'input={"environmentId":"…"}'
  @'
  { __type(name: "Environment") { name } }
  '@ | deployyy graphql`,
		Args: cobra.ArbitraryArgs,
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			if sdl {
				if file != "" {
					return errors.New("--sdl cannot be combined with --file")
				}
				return printSDL(ctx, os.Stdout, args)
			}
			var document string
			switch {
			case file != "" && len(args) > 0:
				return errors.New("Pass a document argument or --file, not both")
			case file != "":
				raw, err := os.ReadFile(file)
				if err != nil {
					return err
				}
				document = string(raw)
			case len(args) > 1:
				return errors.New("Pass at most one GraphQL document argument")
			case len(args) == 1:
				document = args[0]
			case term.IsTerminal(int(os.Stdin.Fd())):
				return command.Help()
			default:
				input, err := io.ReadAll(os.Stdin)
				if err != nil {
					return err
				}
				document = string(input)
			}
			values := map[string]any{}
			for _, variable := range variables {
				name, value, found := strings.Cut(variable, "=")
				if !found {
					return fmt.Errorf("Variable %q has no value. Write name=value", variable)
				}
				// A value that is no JSON is a string.
				var parsed any
				if json.Unmarshal([]byte(value), &parsed) != nil {
					parsed = value
				}
				values[name] = parsed
			}
			headers := map[string]string{}
			if idempotencyKey != "" {
				headers["Idempotency-Key"] = idempotencyKey
			} else if isMutation(document) {
				headers["Idempotency-Key"] = rand.Text()
			}
			answer, err := sendWithHeaders(ctx, document, values, headers)
			if err != nil {
				return err
			}
			defer answer.Body.Close()
			// The gateway adds its diagnostics as `extensions`. The command prints the data and the errors.
			failed := false
			print := func(body []byte, format func(any) ([]byte, error)) error {
				var response struct {
					Data   json.RawMessage   `json:"data,omitempty"`
					Errors []json.RawMessage `json:"errors,omitempty"`
				}
				if err := json.Unmarshal(body, &response); err != nil {
					return fmt.Errorf("The API answered without JSON: %s", strings.TrimSpace(string(body)))
				}
				output, err := format(response)
				if err != nil {
					return err
				}
				os.Stdout.Write(append(output, '\n'))
				failed = failed || len(response.Errors) > 0
				return nil
			}
			if strings.HasPrefix(answer.Header.Get("Content-Type"), "text/event-stream") {
				// A subscription: each `next` event prints as one line, until the API ends the stream or Ctrl-C.
				lines := bufio.NewScanner(answer.Body)
				lines.Buffer(nil, 16<<20)
				event := ""
				for lines.Scan() {
					field, value, _ := strings.Cut(lines.Text(), ":")
					value = strings.TrimPrefix(value, " ")
					if field == "event" {
						event = value
					}
					if field == "data" && event == "next" {
						if err := print([]byte(value), json.Marshal); err != nil {
							return err
						}
					}
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err := lines.Err(); err != nil {
					return err
				}
			} else {
				body, err := io.ReadAll(answer.Body)
				if err != nil {
					return err
				}
				if err := print(body, func(response any) ([]byte, error) { return json.MarshalIndent(response, "", "  ") }); err != nil {
					return err
				}
			}
			if failed {
				return errors.New("The response has errors")
			}
			return nil
		},
	}
	command.Flags().StringArrayVarP(&variables, "variable", "v", nil, "a variable of the document as name=value; a JSON value keeps its type")
	command.Flags().StringVarP(&file, "file", "f", "", "read the GraphQL document from a file")
	command.Flags().BoolVar(&sdl, "sdl", false, "print compact GraphQL SDL from introspection for the schema or named types")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "Idempotency-Key HTTP header value (generated automatically on mutations when omitted)")
	return command
}
