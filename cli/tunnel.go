package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
)

type tunnelAttach struct {
	URL       string
	Ticket    string
	ExpiresAt string
	Service   string
	Engine    string
	Port      int
	Database  string
	Username  string
	Password  string
	VHost     string
}

func tunnelCommand() *cobra.Command {
	var localPort int
	var asJSON bool
	command := &cobra.Command{
		Use:   "tunnel <team>/<project>/<app>/<branch> [service]",
		Short: "Open a local TCP tunnel to a database or other service of an environment",
		Long: `Opens a local TCP port on 127.0.0.1 forwarded over HTTPS through the Deployyy gateway to one service of an environment, such as a database, cache, search engine or queue. A sleeping environment wakes while the tunnel is open.

Without [service], the CLI picks the database service when there is one, or the single tunnelable service. When several services exist, the CLI lists them.

The CLI prints the local address, credentials, connection URL and a ready-to-run client command. Connect TablePlus, DataGrip, DBeaver, psql, mysql, mongosh, redis-cli or a local app to the printed 127.0.0.1 address. Ctrl-C closes the tunnel and removes the temporary network rule.`,
		Example: `  deployyy tunnel acme/shop/api/staging
  deployyy tunnel acme/shop/api/staging db
  deployyy tunnel acme/shop/api/staging analytics --port 15432
  deployyy tunnel acme/shop/api/staging cache
  deployyy tunnel acme/shop/api/staging db --json`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(command *cobra.Command, args []string) error {
			ctx := command.Context()
			envPath := args[0]
			service := ""
			if len(args) == 2 {
				service = args[1]
			}
			if localPort < 0 || localPort > 65535 {
				return fmt.Errorf("Invalid --port %d. Use a port between 1 and 65535", localPort)
			}

			target, err := findEnvironment(ctx, envPath)
			if err != nil {
				return err
			}
			service, err = pickTunnelService(envPath, target.Status.Services, service)
			if err != nil {
				return err
			}
			if target.Level == "PROD" {
				fmt.Fprintf(os.Stderr, "%s is production.\n", envPath)
			}

			created, err := query[struct {
				EnvironmentTunnelCreate struct{ ChangeID string }
			}](ctx, `mutation ($input: EnvironmentTunnelCreateInput!) {
  environmentTunnelCreate(input: $input) {
    changeId
  }
}`, map[string]any{"input": map[string]any{
				"environmentId":  target.ID,
				"idempotencyKey": rand.Text(),
				"tunnel":         map[string]any{"service": service},
			}})
			if err != nil {
				return err
			}
			change := created.EnvironmentTunnelCreate.ChangeID
			cancelTunnel := func(ctx context.Context) error {
				_, err := query[struct{}](ctx, `mutation ($input: ChangeCancelInput!) {
  changeCancel(input: $input) {
    change {
      id
    }
  }
}`, map[string]any{"input": map[string]any{"id": change}})
				return err
			}

			said := ""
			for deadline := time.Now().Add(shellWait); ; {
				state, err := query[struct {
					Node *struct {
						Status  *struct{ Phase, Message string }
						Actions *struct{ TunnelAttach ability }
					}
				}](ctx, `query ($id: ID!) {
  node(id: $id) {
    ... on Change {
      status {
        phase
        message
      }
    }
    ... on CommandRunChange {
      actions {
        tunnelAttach {
          allowed
        }
      }
    }
  }
}`, map[string]any{"id": change})
				if err != nil {
					return err
				}
				if state.Node == nil {
					return errors.New("The tunnel is gone")
				}
				if state.Node.Actions != nil && state.Node.Actions.TunnelAttach.Allowed {
					break
				}
				if status := state.Node.Status; status != nil {
					if slices.Contains([]string{"SUCCEEDED", "FAILED", "STOPPED", "CANCELLED", "REFUSED"}, status.Phase) {
						return fmt.Errorf("The tunnel ended. %s", status.Message)
					}
					if status.Message != "" && status.Message != said {
						said = status.Message
						fmt.Fprintln(os.Stderr, said)
					}
				}
				if time.Now().After(deadline) {
					if err := cancelTunnel(context.WithoutCancel(ctx)); err != nil {
						return err
					}
					return fmt.Errorf("The tunnel did not open in time and is cancelled. %s", strings.TrimSpace(said+" See "+changeLink(envPath, change)))
				}
				select {
				case <-ctx.Done():
					_ = cancelTunnel(context.WithoutCancel(ctx))
					return ctx.Err()
				case <-time.After(pollEvery):
				}
			}

			attach := func(ctx context.Context) (tunnelAttach, error) {
				res, err := query[struct {
					EnvironmentTunnelAttach tunnelAttach
				}](ctx, `mutation ($input: EnvironmentTunnelAttachInput!) {
  environmentTunnelAttach(input: $input) {
    url
    ticket
    expiresAt
    service
    engine
    port
    database
    username
    password
    vhost
  }
}`, map[string]any{"input": map[string]any{"environmentId": target.ID, "changeId": change}})
				return res.EnvironmentTunnelAttach, err
			}

			first, err := attach(ctx)
			if err != nil {
				_ = cancelTunnel(context.WithoutCancel(ctx))
				return err
			}

			listener, err := listenLocal(localPort, first.Port)
			if err != nil {
				_ = cancelTunnel(context.WithoutCancel(ctx))
				return err
			}
			defer listener.Close()
			boundPort := listener.Addr().(*net.TCPAddr).Port

			if err := printTunnelInfo(os.Stdout, envPath, first, boundPort, asJSON); err != nil {
				_ = cancelTunnel(context.WithoutCancel(ctx))
				return err
			}

			// Keep the first ticket ready for the first incoming TCP connection while it is fresh.
			var firstMu sync.Mutex
			firstTicket := &first
			nextTicket := func(ctx context.Context) (string, string, error) {
				firstMu.Lock()
				if firstTicket != nil {
					t := *firstTicket
					firstTicket = nil
					firstMu.Unlock()
					if exp, err := time.Parse(time.RFC3339, t.ExpiresAt); err != nil || time.Until(exp) > 5*time.Second {
						return t.URL, t.Ticket, nil
					}
				} else {
					firstMu.Unlock()
				}
				fresh, err := attach(ctx)
				if err != nil {
					return "", "", err
				}
				return fresh.URL, fresh.Ticket, nil
			}

			serveCtx, stopServe := context.WithCancel(ctx)
			defer stopServe()
			go func() {
				<-serveCtx.Done()
				_ = listener.Close()
			}()

			var active sync.WaitGroup
			for {
				conn, err := listener.Accept()
				if err != nil {
					if serveCtx.Err() != nil {
						break
					}
					continue
				}
				active.Add(1)
				go func(local net.Conn) {
					defer active.Done()
					defer local.Close()
					wsURL, ticket, err := nextTicket(serveCtx)
					if err != nil {
						if serveCtx.Err() == nil {
							fmt.Fprintf(os.Stderr, "Tunnel connection refused: %v\n", err)
						}
						return
					}
					if err := bridgeTunnel(serveCtx, local, wsURL, ticket); err != nil && serveCtx.Err() == nil {
						fmt.Fprintf(os.Stderr, "Tunnel stream closed: %v\n", err)
					}
				}(conn)
			}

			done := make(chan struct{})
			go func() {
				active.Wait()
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
			}
			_ = cancelTunnel(context.WithoutCancel(ctx))
			return ctx.Err()
		},
	}
	command.Flags().IntVarP(&localPort, "port", "p", 0, "local TCP port on 127.0.0.1 (defaults to the service port, or a free port if busy)")
	command.Flags().BoolVar(&asJSON, "json", false, "print the local address, credentials and connection URL as JSON")
	return command
}

func isTunnelableKind(kind string) bool {
	switch kind {
	case "DATABASE", "CACHE", "SEARCH", "QUEUE":
		return true
	}
	return false
}

func pickTunnelService(envPath string, list []struct{ Kind, Name string }, wanted string) (string, error) {
	tunnelable := []struct{ Kind, Name string }{}
	databases := []string{}
	for _, s := range list {
		if !isTunnelableKind(s.Kind) {
			continue
		}
		tunnelable = append(tunnelable, s)
		if s.Kind == "DATABASE" {
			databases = append(databases, s.Name)
		}
	}
	if wanted != "" {
		for _, s := range tunnelable {
			if s.Name == wanted {
				return wanted, nil
			}
		}
		if len(tunnelable) == 0 {
			return "", fmt.Errorf("Environment %s runs no service to tunnel to", envPath)
		}
		return "", fmt.Errorf("Environment %s has no tunnelable service %s. Available: %s", envPath, wanted, formatServiceList(tunnelable))
	}
	switch {
	case len(databases) == 1:
		return databases[0], nil
	case len(tunnelable) == 1:
		return tunnelable[0].Name, nil
	case len(tunnelable) == 0:
		return "", fmt.Errorf("Environment %s runs no service to tunnel to", envPath)
	default:
		return "", fmt.Errorf("Environment %s has services %s. Name one: deployyy tunnel %s %s", envPath, formatServiceList(tunnelable), envPath, tunnelable[0].Name)
	}
}

func formatServiceList(list []struct{ Kind, Name string }) string {
	parts := make([]string, 0, len(list))
	for _, s := range list {
		parts = append(parts, fmt.Sprintf("%s (%s)", s.Name, strings.ToLower(s.Kind)))
	}
	return strings.Join(parts, ", ")
}

func listenLocal(requested, fallback int) (net.Listener, error) {
	if requested > 0 {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", requested))
		if err != nil {
			return nil, fmt.Errorf("Port 127.0.0.1:%d is unavailable: %w", requested, err)
		}
		return l, nil
	}
	if fallback > 0 {
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", fallback)); err == nil {
			return l, nil
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

func bridgeTunnel(ctx context.Context, local net.Conn, wsURL, ticket string) error {
	ws, _, err := websocket.Dial(ctx, wsURL+"?ticket="+url.QueryEscape(ticket), nil)
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(-1)

	pipeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	remote := websocket.NetConn(pipeCtx, ws, websocket.MessageBinary)
	defer remote.Close()

	errs := make(chan error, 2)
	go func() {
		_, err := io.Copy(remote, local)
		cancel()
		errs <- err
	}()
	go func() {
		_, err := io.Copy(local, remote)
		cancel()
		errs <- err
	}()
	err = <-errs
	_ = local.Close()
	_ = remote.Close()
	<-errs
	if errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
		return nil
	}
	var closed websocket.CloseError
	if errors.As(err, &closed) && closed.Code == websocket.StatusNormalClosure {
		return nil
	}
	return err
}

func tunnelURL(info tunnelAttach, port int) string {
	hostPort := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	userInfo := ""
	if info.Username != "" {
		if info.Password != "" {
			userInfo = url.UserPassword(info.Username, info.Password).String() + "@"
		} else {
			userInfo = url.User(info.Username).String() + "@"
		}
	}
	switch strings.ToLower(info.Engine) {
	case "postgres", "postgresql":
		return fmt.Sprintf("postgres://%s%s/%s", userInfo, hostPort, info.Database)
	case "mariadb", "percona", "mysql":
		return fmt.Sprintf("mysql://%s%s/%s", userInfo, hostPort, info.Database)
	case "mongodb":
		return fmt.Sprintf("mongodb://%s%s/%s?authSource=admin", userInfo, hostPort, info.Database)
	case "redis", "valkey":
		return fmt.Sprintf("redis://%s%s", userInfo, hostPort)
	case "rabbitmq":
		vhost := strings.TrimPrefix(info.VHost, "/")
		return fmt.Sprintf("amqp://%s%s/%s", userInfo, hostPort, vhost)
	case "opensearch", "elasticsearch":
		return fmt.Sprintf("http://%s", hostPort)
	default:
		return hostPort
	}
}

func tunnelClientCommand(info tunnelAttach, port int, connURL string) string {
	switch strings.ToLower(info.Engine) {
	case "postgres", "postgresql":
		return fmt.Sprintf("psql %q", connURL)
	case "mariadb", "percona", "mysql":
		return fmt.Sprintf("mysql -h 127.0.0.1 -P %d -u %s -p'%s' %s", port, info.Username, strings.ReplaceAll(info.Password, "'", `'\''`), info.Database)
	case "mongodb":
		return fmt.Sprintf("mongosh %q", connURL)
	case "redis", "valkey":
		return fmt.Sprintf("redis-cli -h 127.0.0.1 -p %d", port)
	default:
		return ""
	}
}

func printTunnelInfo(out io.Writer, envPath string, info tunnelAttach, port int, asJSON bool) error {
	connURL := tunnelURL(info, port)
	cmd := tunnelClientCommand(info, port, connURL)
	if asJSON {
		payload := map[string]any{
			"host":    "127.0.0.1",
			"port":    port,
			"service": info.Service,
			"engine":  info.Engine,
			"url":     connURL,
		}
		if info.Database != "" {
			payload["database"] = info.Database
		}
		if info.Username != "" {
			payload["username"] = info.Username
		}
		if info.Password != "" {
			payload["password"] = info.Password
		}
		if info.VHost != "" {
			payload["vhost"] = info.VHost
		}
		if cmd != "" {
			payload["command"] = cmd
		}
		raw, err := json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(raw))
		return err
	}
	fmt.Fprintf(out, "Tunnel open to %s (%s) on %s\n\n", info.Service, info.Engine, envPath)
	fmt.Fprintf(out, "  Address:   127.0.0.1:%d\n", port)
	if info.Database != "" {
		fmt.Fprintf(out, "  Database:  %s\n", info.Database)
	}
	if info.Username != "" {
		fmt.Fprintf(out, "  Username:  %s\n", info.Username)
	}
	if info.Password != "" {
		fmt.Fprintf(out, "  Password:  %s\n", info.Password)
	}
	if info.VHost != "" {
		fmt.Fprintf(out, "  VHost:     %s\n", info.VHost)
	}
	fmt.Fprintf(out, "  URL:       %s\n", connURL)
	if cmd != "" {
		fmt.Fprintf(out, "\n  %s\n", cmd)
	}
	fmt.Fprintln(out, "\nPress Ctrl-C to close the tunnel.")
	return nil
}
