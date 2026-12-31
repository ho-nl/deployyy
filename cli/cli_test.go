package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Runs the CLI with input as standard input and returns its standard output.
func run(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	stdin, stdout := os.Stdin, os.Stdout
	defer func() { os.Stdin, os.Stdout = stdin, stdout }()
	inRead, inWrite, _ := os.Pipe()
	outRead, outWrite, _ := os.Pipe()
	os.Stdin, os.Stdout = inRead, outWrite
	go func() {
		io.WriteString(inWrite, input)
		inWrite.Close()
	}()
	output := make(chan string)
	go func() {
		all, _ := io.ReadAll(outRead)
		output <- string(all)
	}()
	root := rootCommand()
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	outWrite.Close()
	return <-output, err
}

// setHome points HOME and USERPROFILE to a fresh temporary directory.
func setHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func TestSignInThenGraphQLThenSignOut(t *testing.T) {
	home := setHome(t)
	var challenge string
	var deleted, revoked bool
	access := "access-1"
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)
	reply := func(w http.ResponseWriter, value any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(value)
	}
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/api/graphql", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"authorization_servers": []string{server.URL}, "scopes_supported": []string{"openid", "offline_access"}})
	})
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]string{
			"authorization_endpoint": server.URL + "/authorize",
			"token_endpoint":         server.URL + "/token",
			"registration_endpoint":  server.URL + "/register",
			"revocation_endpoint":    server.URL + "/revoke",
		})
	})
	mux.HandleFunc("POST /register", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		reply(w, map[string]string{"client_id": "cli", "registration_client_uri": server.URL + "/register/cli", "registration_access_token": "registration"})
	})
	mux.HandleFunc("DELETE /register/cli", func(w http.ResponseWriter, r *http.Request) {
		deleted = r.Header.Get("Authorization") == "Bearer registration"
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("client_id") != "cli" || query.Get("code_challenge_method") != "S256" || query.Get("scope") != "openid offline_access" || !strings.HasPrefix(query.Get("redirect_uri"), "http://127.0.0.1:") {
			t.Errorf("authorize request: %s", r.URL.RawQuery)
		}
		challenge = query.Get("code_challenge")
		http.Redirect(w, r, query.Get("redirect_uri")+"?code=code-1&state="+query.Get("state"), http.StatusFound)
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") == "refresh_token" {
			if r.FormValue("refresh_token") != "refresh-1" || r.FormValue("client_id") != "cli" {
				t.Errorf("refresh request: %v", r.Form)
			}
			access = "access-2"
			reply(w, map[string]any{"access_token": access, "refresh_token": "refresh-2", "token_type": "Bearer", "expires_in": 3600})
			return
		}
		verifier := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if r.FormValue("code") != "code-1" || base64.RawURLEncoding.EncodeToString(verifier[:]) != challenge {
			t.Errorf("token request: %v", r.Form)
		}
		reply(w, map[string]any{"access_token": access, "refresh_token": "refresh-1", "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("POST /revoke", func(_ http.ResponseWriter, r *http.Request) {
		revoked = r.FormValue("token") == "refresh-2"
	})
	mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&request)
		if r.Header.Get("Authorization") != "Bearer "+access || strings.Contains(request.Query, "refused") {
			reply(w, map[string]any{"errors": []map[string]string{{"message": "Unauthenticated"}}})
			return
		}
		reply(w, map[string]any{"data": map[string]any{"viewer": map[string]any{"preferredLoginName": "dev@example.com"}, "variables": request.Variables}})
	})
	openBrowser = func(address string) {
		go func() {
			response, err := http.Get(address)
			if err == nil {
				response.Body.Close()
			}
		}()
	}

	if _, err := run(t, "", "login"); err != nil {
		t.Fatal(err)
	}
	output, err := run(t, "", "graphql", "{ viewer { preferredLoginName } }", "-v", "first=2", "-v", "slug=acme", "-v", `input={"a":true}`)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Data struct{ Variables map[string]any }
	}
	json.Unmarshal([]byte(output), &response)
	if got, _ := json.Marshal(response.Data.Variables); string(got) != `{"first":2,"input":{"a":true},"slug":"acme"}` {
		t.Errorf("variables: %s", got)
	}

	// An expired access token: the next call takes a new one with the refresh token and saves the pair.
	file := filepath.Join(home, ".config", "deployyy", "accounts.json")
	accounts, _ := os.ReadFile(file)
	saved := map[string]map[string]any{}
	json.Unmarshal(accounts, &saved)
	saved[server.URL]["token"].(map[string]any)["expiry"] = "2020-01-01T00:00:00Z"
	accounts, _ = json.Marshal(saved)
	os.WriteFile(file, accounts, 0o600)
	if _, err := run(t, "{ viewer { preferredLoginName } }", "graphql"); err != nil {
		t.Fatal(err)
	}
	if accounts, _ = os.ReadFile(file); !strings.Contains(string(accounts), "refresh-2") || strings.Contains(string(accounts), "refresh-1") {
		t.Errorf("the saved sign-in after a refresh: %s", accounts)
	}

	if output, err := run(t, "", "graphql", "{ refused }"); err == nil || !strings.Contains(output, "Unauthenticated") {
		t.Errorf("a response with errors: %v %s", err, output)
	}

	if _, err := run(t, "", "logout"); err != nil || !deleted || !revoked {
		t.Errorf("logout: %v, client deleted %v, token revoked %v", err, deleted, revoked)
	}
	if _, err := run(t, "", "graphql", "{ viewer { id } }"); err == nil || !strings.Contains(err.Error(), "deployyy login") {
		t.Errorf("after logout: %v", err)
	}
}

func TestSubscriptionPrintsEachEvent(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
			t.Errorf("accept: %s", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, ":\n\nevent: next\ndata: {\"data\":{\"tick\":1},\"extensions\":{}}\n\nevent: next\ndata: {\"errors\":[{\"message\":\"late\"}]}\n\nevent: complete\ndata:\n\n")
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)

	output, err := run(t, "", "graphql", "subscription { tick }")
	if err == nil || output != "{\"data\":{\"tick\":1}}\n{\"errors\":[{\"message\":\"late\"}]}\n" {
		t.Errorf("subscription: %v, output %q", err, output)
	}
}

func TestShellRunsAScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mock remote shell uses sh")
	}
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	polls := 0
	script := "echo catalog_product_price\n" + strings.Repeat("# a long script\n", 100) + "printf Ready; cd /; exit 3"
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)
	mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&request)
		switch {
		case strings.Contains(request.Query, "teams(filter"):
			if got, _ := json.Marshal(request.Variables); string(got) != `{"app":"magento","branch":"feature/cart","project":"shop","shell":null,"team":"acme"}` {
				t.Errorf("scope: %s", got)
			}
			io.WriteString(w, `{"data":{"viewer":{"teams":{"nodes":[{"projects":{"nodes":[{"id":"project-1","apps":{"nodes":[{"environments":{"nodes":[{"id":"environment-1","level":"STAGING","actions":{"shellCreate":{"allowed":true}}}]}}]}}]}}]}}}}`)
		case strings.Contains(request.Query, "environmentShellCreate"):
			io.WriteString(w, `{"data":{"environmentShellCreate":{"changeId":"change-1"}}}`)
		case strings.Contains(request.Query, "node(id"):
			polls++
			fmt.Fprintf(w, `{"data":{"node":{"status":{"phase":"PENDING","message":"Waiting for environment main to wake."},"actions":{"shellAttach":{"allowed":%t}}}}}`, polls > 1)
		case strings.Contains(request.Query, "environmentShellAttach"):
			fmt.Fprintf(w, `{"data":{"environmentShellAttach":{"url":"ws%s/v1/attach","ticket":"ticket-1"}}}`, strings.TrimPrefix(server.URL, "http"))
		}
	})
	left := make(chan websocket.StatusCode, 1)
	mux.HandleFunc("GET /v1/attach", func(w http.ResponseWriter, r *http.Request) {
		socket, err := websocket.Accept(w, r, nil)
		if err != nil || r.URL.Query().Get("ticket") != "ticket-1" || r.URL.Query().Get("terminal") != "script" {
			t.Errorf("attach: %v %s", err, r.URL.RawQuery)
			return
		}
		socket.Write(r.Context(), websocket.MessageText, []byte(`{"message":"The shell ends in 7 days"}`))
		// The output of an earlier script, then the prompt.
		socket.Write(r.Context(), websocket.MessageBinary, []byte("\x1b]7770;__deployyy_OLD_start\x07old output\x1b]7770;__deployyy_OLD_end_0\x07\r\n/app$ "))
		var typed []byte
		for !bytes.Contains(typed, []byte("stty echo\n")) {
			_, data, err := socket.Read(r.Context())
			if err != nil {
				t.Errorf("typed: %v", err)
				return
			}
			typed = append(typed, data...)
		}
		// A real shell runs the typed lines. The terminal echoes the last line, ends each line with CR LF and sends small frames.
		// The working directory of the shell after the script is the start of the next script.
		home, after := t.TempDir(), filepath.Join(t.TempDir(), "pwd")
		shell := exec.Command("sh")
		shell.Dir = home
		shell.Stdin = io.MultiReader(bytes.NewReader(typed), strings.NewReader("pwd > "+after+"\n"))
		printed, _ := shell.Output()
		resolved, _ := filepath.EvalSymlinks(home)
		if got, _ := os.ReadFile(after); !slices.Contains([]string{home, resolved}, strings.TrimSpace(string(got))) {
			t.Errorf("the next script starts in %q", got)
		}
		echo := typed[bytes.LastIndex(typed[:len(typed)-1], []byte("\n"))+1:]
		reply := append(echo, bytes.ReplaceAll(printed, []byte("\n"), []byte("\r\n"))...)
		for len(reply) > 0 {
			frame := min(len(reply), 7)
			socket.Write(r.Context(), websocket.MessageBinary, reply[:frame])
			reply = reply[frame:]
		}
		_, _, err = socket.Read(r.Context())
		left <- websocket.CloseStatus(err)
	})

	output, err := run(t, script, "shell", "acme/shop/magento/feature/cart")
	if status := exitStatus(0); !errors.As(err, &status) || status != 3 || output != "catalog_product_price\nReady" || polls != 2 {
		t.Errorf("shell: %v, output %q, polls %d", err, output, polls)
	}
	// The CLI leaves the shell open for the next script.
	if code := <-left; code != websocket.StatusNormalClosure {
		t.Errorf("the CLI closed with %d", code)
	}
}

func TestUpdate(t *testing.T) {
	setHome(t)
	exeName := "deployyy"
	if runtime.GOOS == "windows" {
		exeName += ".exe"
	}
	installed := filepath.Join(t.TempDir(), exeName)
	os.WriteFile(installed, []byte("old"), 0o755)
	executable = func() (string, error) { return installed, nil }
	name := binaryName(runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256([]byte("new"))
	sums := hex.EncodeToString(sum[:]) + "  " + name + "\n"
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	releases, latestRelease = server.URL, server.URL+"/latest"
	mux.HandleFunc("GET /latest", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"tag_name":"v9.9.9"}`) })
	mux.HandleFunc("GET /download/v9.9.9/"+name, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "new") })
	mux.HandleFunc("GET /download/v9.9.9/SHA256SUMS", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, sums) })

	version = "v9.9.9"
	if _, err := run(t, "", "update"); err != nil {
		t.Fatal(err)
	}
	if program, _ := os.ReadFile(installed); string(program) != "old" {
		t.Errorf("the newest release was replaced by %q", program)
	}

	version = "v1.0.0"
	sums = strings.Repeat("0", 64) + "  " + name + "\n"
	if _, err := run(t, "", "update"); err == nil {
		t.Error("a wrong checksum passed")
	}
	if program, _ := os.ReadFile(installed); string(program) != "old" {
		t.Errorf("a wrong checksum installed %q", program)
	}

	sums = hex.EncodeToString(sum[:]) + "  " + name + "\n"
	if _, err := run(t, "", "update"); err != nil {
		t.Fatal(err)
	}
	if program, _ := os.ReadFile(installed); string(program) != "new" {
		t.Errorf("the update installed %q", program)
	}
	if runtime.GOOS != "windows" {
		if mode, _ := os.Stat(installed); mode.Mode().Perm() != 0o755 {
			t.Errorf("mode %v", mode.Mode())
		}
	}
}

// fakeFiles is the Files area of one project and its object store: the upload of one file in parts of partSize bytes.
type fakeFiles struct {
	t         *testing.T
	partSize  int64
	size      int64
	phase     string
	nilStatus int            // polls that return status: null before the controller writes status
	listed    []int          // the parts that the status lists: the parts at the last grant
	stored    map[int][]byte // the parts in the store
	failOnce  map[int]bool
	puts      []int
	request   string
	granted   []any
	input     map[string]any
}

func (f *fakeFiles) parts() int { return int((f.size + f.partSize - 1) / f.partSize) }

func (f *fakeFiles) status() map[string]any {
	listed := []int{}
	listed = append(listed, f.listed...)
	return map[string]any{"phase": f.phase, "partCount": f.parts(), "partSize": f.partSize, "uploadedParts": listed, "requestId": f.request}
}

func (f *fakeFiles) serve(mux *http.ServeMux, server func() string) {
	mux.HandleFunc("PUT /store/{part}", func(w http.ResponseWriter, r *http.Request) {
		var part int
		fmt.Sscan(r.PathValue("part"), &part)
		if r.ContentLength <= 0 || len(r.TransferEncoding) > 0 {
			f.t.Errorf("part %d is sent without a length: %d %v", part, r.ContentLength, r.TransferEncoding)
		}
		body, _ := io.ReadAll(r.Body)
		if f.failOnce[part] {
			delete(f.failOnce, part)
			http.Error(w, "SlowDown", http.StatusServiceUnavailable)
			return
		}
		f.puts = append(f.puts, part)
		f.stored[part] = body
	})
	mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&request)
		reply := func(data any) { json.NewEncoder(w).Encode(map[string]any{"data": data}) }
		switch {
		case strings.Contains(request.Query, "projects(filter"):
			io.WriteString(w, `{"data":{"viewer":{"teams":{"nodes":[{"projects":{"nodes":[{"id":"project-1"}]}}]}}}}`)
		case strings.Contains(request.Query, "projectFileUploadStart"):
			f.input = request.Variables["input"].(map[string]any)
			reply(map[string]any{"projectFileUploadStart": map[string]any{"file": map[string]any{"id": "file-1", "status": map[string]any{"phase": f.phase}}}})
		case strings.Contains(request.Query, "projectFileUploadUpdate"):
			settings := request.Variables["input"].(map[string]any)["settings"].(map[string]any)
			if settings["complete"] == true {
				f.phase = "Ready"
			} else {
				// The operator lists the stored parts when it signs a grant.
				f.request, f.granted, f.listed = settings["requestId"].(string), settings["parts"].([]any), nil
				for part := 1; part <= f.parts(); part++ {
					if f.stored[part] != nil {
						f.listed = append(f.listed, part)
					}
				}
			}
			reply(map[string]any{"projectFileUploadUpdate": map[string]any{"file": map[string]any{"id": "file-1"}}})
		case strings.Contains(request.Query, "projectFileUploadClaim"):
			parts := []map[string]any{}
			for _, part := range f.granted {
				parts = append(parts, map[string]any{"partNumber": part, "putUrl": fmt.Sprintf("%s/store/%v", server(), part)})
			}
			reply(map[string]any{"projectFileUploadClaim": map[string]any{"upload": map[string]any{"requestId": f.request, "parts": parts}}})
		case strings.Contains(request.Query, "on ProjectFile"):
			if f.nilStatus > 0 {
				f.nilStatus--
				reply(map[string]any{"node": map[string]any{"id": "file-1", "status": nil}})
				return
			}
			reply(map[string]any{"node": map[string]any{"id": "file-1", "status": f.status()}})
		default:
			f.t.Errorf("unexpected query %s", request.Query)
		}
	})
}

// An upload resumes: the parts that the store holds are not sent again, a part that fails is sent again, and each part has a length.
func TestFilesUploadResumes(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	pollEvery = time.Millisecond
	content := []byte("0123456789abcdefghij")
	local := filepath.Join(t.TempDir(), "shops.sql.gz")
	os.WriteFile(local, content, 0o600)
	files := &fakeFiles{t: t, partSize: 6, size: int64(len(content)), phase: "Uploading", nilStatus: 2,
		// Part 1 is listed; part 2 reached the store after the last grant of a broken run.
		listed: []int{1}, stored: map[int][]byte{1: content[:6], 2: content[6:12]}, failOnce: map[int]bool{4: true}}
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)
	files.serve(mux, func() string { return server.URL })

	output, err := run(t, "", "files", "upload", local, "--project", "acme/shop", "--path", "imports")
	if err != nil || output != "file-1\n" {
		t.Fatalf("upload: %v, output %q", err, output)
	}
	block := sha256.Sum256(content)
	want := sha256.Sum256(block[:])
	if files.input["fileName"] != "imports/shops.sql.gz" || files.input["fingerprint"] != hex.EncodeToString(want[:]) || files.input["projectId"] != "project-1" {
		t.Errorf("start: %v", files.input)
	}
	slices.Sort(files.puts)
	if !slices.Equal(files.puts, []int{3, 4}) {
		t.Errorf("parts sent: %v, want 3 and 4 once", files.puts)
	}
	if got := bytes.Join([][]byte{files.stored[1], files.stored[2], files.stored[3], files.stored[4]}, nil); !bytes.Equal(got, content) || files.phase != "Ready" {
		t.Errorf("stored %q, phase %s", got, files.phase)
	}
}

// An import into the running database uploads a local file, names the choice, sends the -v values with the request, and follows the change until it ends.
func TestDatabaseImportIntoTheRunningDatabase(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	pollEvery = time.Millisecond
	local := filepath.Join(t.TempDir(), "shop_9999.sql.gz")
	os.WriteFile(local, []byte("dump"), 0o600)
	var created map[string]any
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&request)
		switch {
		case strings.Contains(request.Query, "environments(filter"):
			io.WriteString(w, `{"data":{"viewer":{"teams":{"nodes":[{"projects":{"nodes":[{"id":"project-1","apps":{"nodes":[{"environments":{"nodes":[{"id":"environment-1","level":"PREVIEW","status":{"services":[{"kind":"CACHE","name":"redis"},{"kind":"DATABASE","name":"db"}]}}]}}]}}]}}]}}}}`)
		case strings.Contains(request.Query, "projectFileUploadStart"):
			if name := request.Variables["input"].(map[string]any)["fileName"]; name != "imports/shop_9999.sql.gz" {
				t.Errorf("file name %v", name)
			}
			io.WriteString(w, `{"data":{"projectFileUploadStart":{"file":{"id":"file-1","status":{"phase":"Ready"}}}}}`)
		case strings.Contains(request.Query, "databaseImport(input"):
			created = request.Variables["input"].(map[string]any)
			polls = 0
			io.WriteString(w, `{"data":{"databaseImport":{"change":{"id":"gid://deployyy/DatabaseImportChange/shop-preview-1/database-import-1"}}}}`)
		case strings.Contains(request.Query, "on DatabaseImportChange"):
			polls++
			state, message := "RUNNING", "Loading 2 databases"
			if polls > 3 {
				state, message = "SUCCEEDED", "The file is loaded into the running database of preview-1."
			}
			fmt.Fprintf(w, `{"data":{"node":{"state":%q,"message":%q,"steps":[{"name":"check","state":"SUCCEEDED","detail":null},{"name":"db","state":"RUNNING","detail":null,"activity":{"done":50,"of":100,"unit":"rows"}}],"actions":{"approve":{"allowed":false}}}}}`, state, message)
		default:
			t.Errorf("unexpected query %s", request.Query)
		}
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)

	output, err := run(t, "", "database", "import", local, "--environment", "acme/shop/laravel/preview-1", "--into-running", "--database", "shop_9999", "--no-snapshot", "-v", "APP_KEY=base64:key")
	if err != nil || output != "The file is loaded into the running database of preview-1.\n" {
		t.Fatalf("import: %v, output %q", err, output)
	}
	if created["environmentId"] != "environment-1" || created["service"] != "db" || created["file"] != "file-1" || created["into"] != "RUNNING" || created["database"] != "shop_9999" || created["snapshot"] != false {
		t.Errorf("import: %v", created)
	}
	if got, _ := json.Marshal(created["variables"]); string(got) != `[{"key":"APP_KEY","value":"base64:key"}]` {
		t.Errorf("variables: %s", got)
	}

	if _, err := run(t, "", "database", "import", local, "--environment", "acme/shop/laravel/preview-1"); err != nil {
		t.Errorf("an import into a new database: %v", err)
	}
	if created["into"] != nil || created["snapshot"] != nil {
		t.Errorf("an import into a new database: %v", created)
	}
	if _, err := run(t, "", "database", "import", local, "--environment", "acme/shop/laravel/preview-1", "-v", "APP_KEY"); err == nil || !strings.Contains(err.Error(), "NAME=value") {
		t.Errorf("a variable without a value: %v", err)
	}

	if _, err := run(t, "", "database", "import", local, "--environment", "acme/shop/laravel/preview-1", "--database", "shop_9999"); err == nil || !strings.Contains(err.Error(), "--into-running") {
		t.Errorf("a database name without --into-running: %v", err)
	}
}

func TestRefreshFollowsAMovedSignInService(t *testing.T) {
	home := setHome(t)
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)
	mux.HandleFunc("/.well-known/oauth-protected-resource/api/graphql", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"authorization_servers": []string{server.URL + "/new"}})
	})
	mux.HandleFunc("/new/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"token_endpoint":        server.URL + "/new/token",
			"revocation_endpoint":   server.URL + "/new/revoke",
			"registration_endpoint": server.URL + "/new/register",
		})
	})
	mux.HandleFunc("/new/token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("refresh_token") != "refresh" {
			t.Errorf("refresh token: %q", r.FormValue("refresh_token"))
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"access_token":"fresh","token_type":"Bearer","refresh_token":"refresh2","expires_in":3600}`)
	})
	mux.HandleFunc("/api/graphql", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fresh" {
			t.Errorf("authorization: %q", r.Header.Get("Authorization"))
		}
		io.WriteString(w, `{"data":{"viewer":{"id":"v"}}}`)
	})
	// The saved endpoints name a host that no longer answers.
	file := filepath.Join(home, ".config", "deployyy", "accounts.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	saved := map[string]any{server.URL: map[string]any{
		"client_id":               "client",
		"registration_client_uri": "http://127.0.0.1:1/old/register/client",
		"token_endpoint":          "http://127.0.0.1:1/old/token",
		"revocation_endpoint":     "http://127.0.0.1:1/old/revoke",
		"token":                   map[string]any{"access_token": "stale", "refresh_token": "refresh", "expiry": "2000-01-01T00:00:00Z"},
	}}
	body, _ := json.Marshal(saved)
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := run(t, "", "graphql", "{ viewer { id } }"); err != nil {
		t.Fatalf("graphql: %v", err)
	}
	stored, _ := os.ReadFile(file)
	for _, want := range []string{server.URL + "/new/token", server.URL + "/new/revoke", strings.TrimPrefix(server.URL, "http://") + "/old/register/client", "refresh2"} {
		if !strings.Contains(string(stored), want) {
			t.Errorf("accounts.json lacks %s: %s", want, stored)
		}
	}
}

// fakeRclone serves a release archive of rclone for each platform: a script that writes its arguments and the endpoint of its remote, and logs the stats of a copy of 2 files with 1 failed file. A retry copies the file later.jpg.
func fakeRclone(t *testing.T, mux *http.ServeMux, record string) {
	t.Helper()
	script := `#!/bin/sh
printf '%s\n' "$@" > ` + record + `
echo "$RCLONE_CONFIG_DEPLOYYY_ENDPOINT $RCLONE_CONFIG_DEPLOYYY_ACCESS_KEY_ID" >> ` + record + `
echo '{"level":"error","msg":"Failed to copy: denied","object":"b/broken.jpg"}' >&2
echo '{"level":"error","msg":"Failed to copy: no space left on device","object":"b/later.jpg"}' >&2
echo '{"level":"info","msg":"Copied (new)","object":"b/later.jpg"}' >&2
echo '{"level":"notice","msg":"stats","stats":{"bytes":2048,"totalBytes":4096,"transfers":2,"totalTransfers":3,"errors":1,"speed":1024,"eta":2}}' >&2
exit 1
`
	for platform := range rcloneSums {
		var archive bytes.Buffer
		files := zip.NewWriter(&archive)
		entry, _ := files.CreateHeader(&zip.FileHeader{Name: "rclone-" + rcloneVersion + "-" + platform + "/" + rcloneBinary(platform)})
		io.WriteString(entry, script)
		files.Close()
		sum := sha256.Sum256(archive.Bytes())
		rcloneSums[platform] = hex.EncodeToString(sum[:])
		body := archive.Bytes()
		mux.HandleFunc("GET /rclone/"+rcloneVersion+"/rclone-"+rcloneVersion+"-"+platform+".zip", func(w http.ResponseWriter, r *http.Request) { w.Write(body) })
	}
}

// transferAPI stubs the API of a transfer and the downloads of rclone. It returns the file of the arguments of rclone, the start and the updates.
func transferAPI(t *testing.T) (string, *map[string]any, *[]map[string]any) {
	t.Helper()
	setHome(t)
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv("LOCALAPPDATA", cache)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	pollEvery = time.Millisecond
	sums := maps.Clone(rcloneSums)
	t.Cleanup(func() { rcloneSums = sums })
	record := filepath.Join(t.TempDir(), "rclone.args")
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Setenv("DEPLOYYY_API", server.URL)
	rcloneDownloads = server.URL + "/rclone"
	fakeRclone(t, mux, record)
	var started map[string]any
	var updates []map[string]any
	connects := 0
	mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&request)
		reply := func(data any) { json.NewEncoder(w).Encode(map[string]any{"data": data}) }
		transfer := map[string]any{"id": "transfer-1", "status": map[string]any{"phase": "PENDING"}}
		switch {
		case strings.Contains(request.Query, "projects(filter"):
			io.WriteString(w, `{"data":{"viewer":{"teams":{"nodes":[{"projects":{"nodes":[{"id":"project-1","fileLocations":[{"folders":["storage/app/beeld"]}]}]}}]}}}}`)
		case strings.Contains(request.Query, "fileTransferStart"):
			started = request.Variables["input"].(map[string]any)
			reply(map[string]any{"fileTransferStart": map[string]any{"transfer": transfer}})
		case strings.Contains(request.Query, "fileTransferConnect"):
			connects++
			payload := map[string]any{"transfer": transfer}
			if connects > 1 {
				payload["connection"] = map[string]any{"endpoint": "https://t--transfer.acme.deployyy.app", "bucket": "data",
					"accessKeyId": "AKIAAAAAAAAAAAAAAAAA", "secretAccessKey": "secret", "expiresAt": "2026-11-24T10:00:00Z"}
			}
			reply(map[string]any{"fileTransferConnect": payload})
		case strings.Contains(request.Query, "fileTransferUpdate"):
			updates = append(updates, request.Variables["input"].(map[string]any))
			reply(map[string]any{"fileTransferUpdate": map[string]any{"transfer": transfer}})
		default:
			t.Errorf("unexpected query %s", request.Query)
		}
	})
	return record, &started, &updates
}

// An upload of a folder to a location starts a transfer, runs rclone on its endpoint, reports the failed file and ends the transfer.
func TestFilesUploadCopiesThroughATransfer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake rclone uses sh")
	}
	record, started, updates := transferAPI(t)
	source := t.TempDir()
	_, err := run(t, "", "files", "upload", source, "images:storage/app/beeld/", "--project", "acme/shop", "--transfers", "8")
	if err == nil || err.Error() != "1 file failed. Run the same command again to copy them" {
		t.Fatalf("upload: %v", err)
	}
	if (*started)["projectId"] != "project-1" || (*started)["location"] != "images" || (*started)["access"] != "WRITE" {
		t.Errorf("start: %v", *started)
	}
	args, _ := os.ReadFile(record)
	lines := strings.Split(strings.TrimSpace(string(args)), "\n")
	if lines[0] != "copy" || lines[1] != source || lines[2] != "deployyy:data/storage/app/beeld" || !slices.Contains(lines, "8") {
		t.Errorf("rclone ran with %q", lines)
	}
	if lines[len(lines)-1] != "https://t--transfer.acme.deployyy.app AKIAAAAAAAAAAAAAAAAA" {
		t.Errorf("the remote is the endpoint of the transfer: %q", lines[len(lines)-1])
	}
	last := (*updates)[len(*updates)-1]
	report, _ := last["report"].(map[string]any)
	if last["end"] != true || report["failedFiles"] != float64(1) || report["bytes"] != float64(2048) || fmt.Sprint(report["failed"]) != "[b/broken.jpg]" {
		t.Errorf("the transfer ends with the report: %v", last)
	}
}

// An upload to a path outside the folders of the location starts no transfer.
func TestFilesUploadRefusesAPathOutsideTheFolders(t *testing.T) {
	_, started, _ := transferAPI(t)
	_, err := run(t, "", "files", "upload", t.TempDir(), "images:storage/app/beeldbank", "--project", "acme/shop")
	if err == nil || err.Error() != "The location images holds the folders storage/app/beeld. The path storage/app/beeldbank is outside these folders" || *started != nil {
		t.Fatalf("upload: %v, transfer %v", err, *started)
	}
}

// --from runs rclone on the server of the person with the keys in a temporary folder, and removes the folder.
func TestFilesUploadFromAServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}
	record, _, updates := transferAPI(t)
	// ssh runs the command of the server on this machine.
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nwhile [ \"$1\" = \"-o\" ]; do shift 2; done\nshift\nexec sh -c \"$1\"\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TMPDIR", t.TempDir())
	_, err := run(t, "", "files", "upload", "--from", "deploy@shop.example.com:/data/beeld", "images:storage/app/beeld", "--project", "acme/shop", "--delete")
	if err == nil || !strings.Contains(err.Error(), "1 file failed") {
		t.Fatalf("upload: %v", err)
	}
	args, _ := os.ReadFile(record)
	lines := strings.Split(strings.TrimSpace(string(args)), "\n")
	if lines[0] != "--config" || !strings.HasSuffix(lines[1], "/rclone.conf") || lines[2] != "sync" || lines[3] != "/data/beeld" {
		t.Errorf("rclone ran on the server with %q", lines)
	}
	if entries, _ := os.ReadDir(os.Getenv("TMPDIR")); len(entries) != 0 {
		t.Errorf("the folder of rclone and the keys stays on the server: %v", entries)
	}
	if last := (*updates)[len(*updates)-1]; last["end"] != true {
		t.Errorf("the transfer ends: %v", last)
	}
}

// --from-s3 starts a transfer with the bucket of another S3 store as its source, with the keys of the environment, and prints the
// progress of the copy of the platform until the copy ends.
func TestFilesUploadFromABucket(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	copyPollEvery = time.Millisecond
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Setenv("DEPLOYYY_API", server.URL)
	var started map[string]any
	reads := 0
	phase := "SUCCEEDED"
	mux.HandleFunc("POST /api/graphql", func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&request)
		reply := func(data any) { json.NewEncoder(w).Encode(map[string]any{"data": data}) }
		switch {
		case strings.Contains(request.Query, "projects(filter"):
			io.WriteString(w, `{"data":{"viewer":{"teams":{"nodes":[{"projects":{"nodes":[{"id":"project-1","fileLocations":[{"folders":[]}]}]}}]}}}}`)
		case strings.Contains(request.Query, "fileTransferStart"):
			started = request.Variables["input"].(map[string]any)
			reply(map[string]any{"fileTransferStart": map[string]any{"transfer": map[string]any{"id": "transfer-1"}}})
		case strings.Contains(request.Query, "node(id"):
			reads++
			status := map[string]any{"phase": "RUNNING", "message": "1.0 GB of 4.0 GB and 1200 of 4788 files copied"}
			if reads > 1 {
				status = map[string]any{"phase": phase, "message": "4788 files copied, 4.2 GB"}
			}
			reply(map[string]any{"node": map[string]any{"status": status}})
		default:
			t.Errorf("unexpected query %s", request.Query)
		}
	})
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	_, err := run(t, "", "files", "upload", "--from-s3", "shop-media/pub/media", "media@main:pub/media", "--project", "acme/shop")
	if err == nil || err.Error() != "Set the keys of the S3 store in AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY" {
		t.Fatalf("upload without keys: %v", err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "OVHKEY")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "ovh-secret")
	if _, err := run(t, "", "files", "upload", "--from-s3", "/shop-media/pub/media/", "media@main:pub/media/", "--project", "acme/shop",
		"--s3-endpoint", "https://s3.gra.io.cloud.ovh.net", "--s3-region", "gra", "--delete", "--checkers", "64"); err != nil {
		t.Fatalf("upload: %v", err)
	}
	source, _ := started["source"].(map[string]any)
	want := `{"accessKeyId":"OVHKEY","bucket":"shop-media","checkers":64,"delete":true,"endpoint":"https://s3.gra.io.cloud.ovh.net","folder":"pub/media","path":"pub/media","region":"gra","secretAccessKey":"ovh-secret","transfers":16}`
	if got, _ := json.Marshal(source); string(got) != want || started["location"] != "media@main" || started["access"] != "WRITE" {
		t.Errorf("start %v\nsource %s\nwant   %s", started, got, want)
	}
	reads, phase = 0, "FAILED"
	if _, err := run(t, "", "files", "upload", "--from-s3", "shop-media", "media@main:", "--project", "acme/shop"); err == nil || err.Error() != "4788 files copied, 4.2 GB" {
		t.Errorf("a failed copy ends with its sentence: %v", err)
	}
	if _, err := run(t, "", "files", "upload", "./media", "--from-s3", "shop-media", "media@main:pub/media", "--project", "acme/shop"); err == nil {
		t.Error("two sources")
	}
	if _, err := run(t, "", "files", "upload", "--from-s3", "/", "media@main:pub/media", "--project", "acme/shop"); err == nil {
		t.Error("an empty bucket")
	}
}

func TestLocationPath(t *testing.T) {
	for argument, want := range map[string]string{
		"images:storage/app/beeld/":  "images storage/app/beeld true",
		"files@rc:":                  "files@rc  true",
		"./beeld":                    "  false",
		"/var/www/a:b":               "  false",
		`C:\Users\dev\backup.sql.gz`: "  false",
		`C:/Users/dev/backup.sql.gz`: "  false",
		`.\dir\a:b`:                  "  false",
	} {
		location, folder, ok := locationPath(argument)
		if got := fmt.Sprint(location, " ", folder, " ", ok); got != want {
			t.Errorf("%s: %q, want %q", argument, got, want)
		}
	}
}

func TestBinaryNameAndRclonePlatforms(t *testing.T) {
	for _, tc := range []struct {
		goos, goarch, wantBin, wantRclone, wantRcloneExe string
	}{
		{"darwin", "amd64", "deployyy-darwin-amd64", "osx-amd64", "rclone"},
		{"darwin", "arm64", "deployyy-darwin-arm64", "osx-arm64", "rclone"},
		{"linux", "amd64", "deployyy-linux-amd64", "linux-amd64", "rclone"},
		{"linux", "arm64", "deployyy-linux-arm64", "linux-arm64", "rclone"},
		{"windows", "amd64", "deployyy-windows-amd64.exe", "windows-amd64", "rclone.exe"},
		{"windows", "arm64", "deployyy-windows-arm64.exe", "windows-arm64", "rclone.exe"},
	} {
		if got := binaryName(tc.goos, tc.goarch); got != tc.wantBin {
			t.Errorf("binaryName(%s, %s) = %q, want %q", tc.goos, tc.goarch, got, tc.wantBin)
		}
		platform, err := rclonePlatform(tc.goos, tc.goarch)
		if err != nil || platform != tc.wantRclone {
			t.Errorf("rclonePlatform(%s, %s) = %q, %v; want %q", tc.goos, tc.goarch, platform, err, tc.wantRclone)
		}
		if got := rcloneBinary(platform); got != tc.wantRcloneExe {
			t.Errorf("rcloneBinary(%s) = %q, want %q", platform, got, tc.wantRcloneExe)
		}
		if rcloneSums[platform] == "" {
			t.Errorf("rcloneSums lacks %s", platform)
		}
	}
}

func TestLogsPrintsEachPageThenFollows(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	line := func(at, level, text string) string {
		return fmt.Sprintf(`{"at":%q,"level":%q,"source":"magento-web","text":%q,"environment":{"branch":"main","app":{"slug":"magento","project":{"slug":"shop"}}}}`, at, level, text)
	}
	var filters []any
	subscriptions := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&request)
		filters = append(filters, request.Variables["filter"])
		switch {
		case strings.Contains(fmt.Sprint(request.Variables["filter"]), "refused"):
			fmt.Fprint(w, `{"errors":[{"message":"The pattern refused is too broad"}]}`)
		case strings.Contains(request.Query, "scope: team(slug: $team)") && strings.Contains(request.Query, "last: 1000, before: $before") && request.Variables["before"] == nil:
			fmt.Fprintf(w, `{"data":{"scope":{"id":"gid://deployyy/Team/acme","allLogs":{"liveCursor":"live-0","edges":[{"cursor":"c2","node":%s},{"cursor":"c1","node":%s}],"pageInfo":{"hasPreviousPage":true,"startCursor":"c2"}}}}}`, line("10:02", "WARNING", "second"), line("10:01", "CRITICAL", "first"))
		case strings.Contains(request.Query, "scope: team(slug: $team)") && request.Variables["before"] == "c2":
			fmt.Fprintf(w, `{"data":{"scope":{"id":"gid://deployyy/Team/acme","allLogs":{"liveCursor":"live-1","edges":[{"cursor":"c3","node":%s}],"pageInfo":{"hasPreviousPage":false,"startCursor":"c3"}}}}}`, line("10:03", "ERROR", "third"))
		case request.Variables["branch"] != nil:
			if request.Variables["branch"] != "feature/mageos-4.0" || request.Variables["app"] != "magento" {
				t.Errorf("environment variables: %v", request.Variables)
			}
			fmt.Fprint(w, `{"data":{"scope":{"id":"gid://deployyy/Environment/shop-feature","allLogs":{"liveCursor":"live-0","edges":[],"pageInfo":{"hasPreviousPage":false,"startCursor":null}}}}}`)
		case strings.Contains(request.Query, "logUpdates"):
			subscriptions++
			w.Header().Set("Content-Type", "text/event-stream")
			if subscriptions == 1 {
				if request.Variables["after"] != "live-1" || request.Variables["id"] != "gid://deployyy/Team/acme" {
					t.Errorf("subscription variables: %v", request.Variables)
				}
				fmt.Fprintf(w, "event: next\ndata: {\"data\":{\"logUpdates\":{\"type\":\"DATA\",\"cursor\":\"live-2\",\"edges\":[{\"cursor\":\"c4\",\"node\":%s}]}}}\n\nevent: next\ndata: {\"data\":{\"logUpdates\":{\"type\":\"RESET\",\"cursor\":\"live-3\",\"edges\":[]}}}\n\n", line("10:04", "ERROR", "fourth"))
				return
			}
			if request.Variables["after"] != "live-3" {
				t.Errorf("reopened after %v", request.Variables["after"])
			}
			fmt.Fprintf(w, "event: next\ndata: {\"data\":{\"logUpdates\":{\"type\":\"DATA\",\"cursor\":\"live-4\",\"edges\":[{\"cursor\":\"c5\",\"node\":%s}]}}}\n\nevent: complete\ndata:\n\n", strings.Replace(line("10:05", "INFO", "fifth"), `"text":"fifth"`, `"text":"fifth","fields":[{"name":"logger","value":"cnpg"},{"name":"stacktrace","value":"a.go:1\nb.go:2"}]`, 1))
		default:
			t.Errorf("unexpected query %s", request.Query)
		}
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)

	output, err := run(t, "", "logs", "acme", "--level", "error,warn", "--level", "critical", "--since", "2h", "--search", "SQLSTATE", "--source", "magento-web", "-f")
	want := "10:01 CRITICAL shop/magento/main magento-web first\n" +
		"10:02 WARNING  shop/magento/main magento-web second\n" +
		"10:03 ERROR    shop/magento/main magento-web third\n" +
		"10:04 ERROR    shop/magento/main magento-web fourth\n" +
		"10:05 INFO     shop/magento/main magento-web fifth logger=cnpg stacktrace=\"a.go:1\\nb.go:2\"\n"
	if err != nil || output != want {
		t.Fatalf("logs: %v, output %q", err, output)
	}
	filter, _ := json.Marshal(filters[0])
	if string(filter) != `{"lastSeconds":7200,"levels":["ERROR","WARNING","CRITICAL"],"search":"SQLSTATE","sources":["magento-web"]}` {
		t.Errorf("filter %s", filter)
	}
	if subscriptions != 2 {
		t.Errorf("subscriptions %d", subscriptions)
	}

	filters = nil
	output, err = run(t, "", "logs", "acme", "--json", "--since", "2026-11-27T09:00:00+01:00")
	if err != nil || !strings.HasPrefix(output, line("10:01", "CRITICAL", "first")+"\n") || strings.Count(output, "\n") != 3 {
		t.Errorf("json: %v, output %q", err, output)
	}
	if filter, _ := json.Marshal(filters[0]); string(filter) != `{"since":"2026-11-27T08:00:00Z"}` {
		t.Errorf("since filter %s", filter)
	}

	filters = nil
	_, err = run(t, "", "logs", "acme", "--grep", "SQLSTATE", "--grep", "(?i)deadlock", "--grep-v", "GET /health", "-i", "--except-level", "debug,warn", "--except-source", "database", "--except-source", "redis", "--level", "error", "--source", "magento-web")
	if filter, _ := json.Marshal(filters[0]); err != nil || string(filter) != `{"exceptLevels":["DEBUG","WARNING"],"exceptPatterns":["(?i)GET /health"],"exceptSources":["database","redis"],"levels":["ERROR"],"patterns":["(?i)SQLSTATE","(?i)deadlock"],"sources":["magento-web"]}` {
		t.Errorf("pattern filter: %v, %s", err, filter)
	}
	filters = nil
	_, err = run(t, "", "logs", "acme", "--change", "gid://deployyy/DeployyyBuild/b-1", "--change", "gid://deployyy/Deployment/shop-main/release", "--except-change", "gid://deployyy/Setup/shop-main/setup")
	if filter, _ := json.Marshal(filters[0]); err != nil || string(filter) != `{"changes":["gid://deployyy/DeployyyBuild/b-1","gid://deployyy/Deployment/shop-main/release"],"exceptChanges":["gid://deployyy/Setup/shop-main/setup"]}` {
		t.Errorf("change filter: %v, %s", err, filter)
	}
	filters = nil
	_, err = run(t, "", "logs", "acme", "--grep", "a,b", "--grep-v", "c")
	if filter, _ := json.Marshal(filters[0]); err != nil || string(filter) != `{"exceptPatterns":["c"],"patterns":["a,b"]}` {
		t.Errorf("comma pattern: %v, %s", err, filter)
	}

	filters = nil
	if _, err := run(t, "", "logs", "acme", "--grep-v", "SQLSTATE[23000"); err == nil || !strings.Contains(err.Error(), `Pattern "SQLSTATE[23000" is not a valid RE2 expression`) || len(filters) != 0 {
		t.Errorf("bad pattern: %v, %d requests", err, len(filters))
	}
	if _, err := run(t, "", "logs", "acme", "--grep", "refused"); err == nil || err.Error() != "The pattern refused is too broad" {
		t.Errorf("refused pattern: %v", err)
	}

	if _, err := run(t, "", "logs", "acme/shop/magento/feature/mageos-4.0"); err != nil {
		t.Errorf("a branch with a slash: %v", err)
	}
	for _, args := range [][]string{{"logs", "acme/shop/magento/"}, {"logs", "acme//magento"}, {"logs", "acme", "--level", "loud"}, {"logs", "acme", "--except-level", "loud"}, {"logs", "acme", "--since", "yesterday"}} {
		if _, err := run(t, "", args...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
}

func TestLogsPrintsTheFirstPageBeforeTheNextPageArrives(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	firstLine := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Variables map[string]any }
		json.NewDecoder(r.Body).Decode(&request)
		node := func(text string) string {
			return fmt.Sprintf(`{"at":"10:00","level":"INFO","source":"web","text":%q,"environment":null}`, text)
		}
		if request.Variables["before"] == nil {
			fmt.Fprintf(w, `{"data":{"scope":{"id":"gid://deployyy/Environment/main","allLogs":{"liveCursor":"live","edges":[{"cursor":"c1","node":%s}],"pageInfo":{"hasPreviousPage":true,"startCursor":"c1"}}}}}`, node("oldest"))
			return
		}
		select {
		case <-firstLine:
		case <-time.After(5 * time.Second):
			t.Error("the CLI asked for the second page before it printed the first page")
		}
		fmt.Fprintf(w, `{"data":{"scope":{"id":"gid://deployyy/Environment/main","allLogs":{"liveCursor":"ignored","edges":[{"cursor":"c2","node":%s}],"pageInfo":{"hasPreviousPage":false,"startCursor":"c2"}}}}}`, node("newest"))
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)

	stdout := os.Stdout
	defer func() { os.Stdout = stdout }()
	outRead, outWrite, _ := os.Pipe()
	os.Stdout = outWrite
	done := make(chan error)
	go func() {
		root := rootCommand()
		root.SetArgs([]string{"logs", "acme/shop/magento/main"})
		err := root.ExecuteContext(context.Background())
		outWrite.Close()
		done <- err
	}()
	lines := bufio.NewReader(outRead)
	first, _ := lines.ReadString('\n')
	close(firstLine)
	rest, _ := io.ReadAll(lines)
	if err := <-done; err != nil || first != "10:00 INFO     web oldest\n" || string(rest) != "10:00 INFO     web newest\n" {
		t.Errorf("logs: %v, first %q, rest %q", err, first, rest)
	}
}

// stderr runs the CLI and returns its standard error.
func stderr(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	saved := os.Stderr
	defer func() { os.Stderr = saved }()
	read, write, _ := os.Pipe()
	os.Stderr = write
	printed := make(chan string)
	go func() {
		all, _ := io.ReadAll(read)
		printed <- string(all)
	}()
	_, err := run(t, input, args...)
	write.Close()
	return <-printed, err
}

// A shell that does not open in time is cancelled, and the CLI names what the shell waits for and the change.
func TestShellStopsWhenItDoesNotOpen(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	pollEvery, shellWait = time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { pollEvery, shellWait = time.Second, 5*time.Minute })
	cancelled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Query string }
		json.NewDecoder(r.Body).Decode(&request)
		switch {
		case strings.Contains(request.Query, "teams(filter"):
			io.WriteString(w, `{"data":{"viewer":{"teams":{"nodes":[{"projects":{"nodes":[{"apps":{"nodes":[{"environments":{"nodes":[{"id":"environment-1","level":"PROD","actions":{"shellCreate":{"allowed":true}}}]}}]}}]}}]}}}}`)
		case strings.Contains(request.Query, "environmentShellCreate"):
			io.WriteString(w, `{"data":{"environmentShellCreate":{"changeId":"gid://deployyy/CommandRun/shop-main/cmd-1"}}}`)
		case strings.Contains(request.Query, "changeCancel"):
			cancelled = true
			io.WriteString(w, `{"data":{"changeCancel":{"change":{"id":"x"}}}}`)
		case strings.Contains(request.Query, "node(id"):
			io.WriteString(w, `{"data":{"node":{"status":{"phase":"PENDING","message":"Waiting for the data move of environment main to finish."},"actions":{"shellAttach":{"allowed":false}}}}}`)
		}
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)
	printed, err := stderr(t, "bin/magento cache:flush\n", "shell", "acme/shop/magento/main")
	want := "The shell did not open in time and is cancelled. Waiting for the data move of environment main to finish. See " + server.URL + "/acme/shop/magento/main/~/changes?change=gid%3A%2F%2Fdeployyy%2FCommandRun%2Fshop-main%2Fcmd-1"
	if err == nil || err.Error() != want || !cancelled {
		t.Fatalf("shell: %v, cancelled %v", err, cancelled)
	}
	if !strings.Contains(printed, "Waiting for the data move of environment main to finish.\n") {
		t.Errorf("the CLI prints the waiting sentence: %q", printed)
	}
}

// An import prints the address of the change and each sentence of a step that waits, such as an approval.
func TestDatabaseImportPrintsWhatItWaitsFor(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	pollEvery = time.Millisecond
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Query string }
		json.NewDecoder(r.Body).Decode(&request)
		switch {
		case strings.Contains(request.Query, "environments(filter"):
			io.WriteString(w, `{"data":{"viewer":{"teams":{"nodes":[{"projects":{"nodes":[{"id":"project-1","apps":{"nodes":[{"environments":{"nodes":[{"id":"environment-1","level":"PROD","status":{"services":[{"kind":"DATABASE","name":"db"}]}}]}}]}}]}}]}}}}`)
		case strings.Contains(request.Query, "files(folder"):
			io.WriteString(w, `{"data":{"node":{"files":{"nodes":[{"id":"file-1","fileName":"imports/prod.sql.gz","status":{"phase":"Ready"}}]}}}}`)
		case strings.Contains(request.Query, "databaseImport(input"):
			io.WriteString(w, `{"data":{"databaseImport":{"change":{"id":"gid://deployyy/DatabaseImportChange/shop-main/import-1"}}}}`)
		case strings.Contains(request.Query, "on DatabaseImportChange"):
			polls++
			state, ask := "WAITING", `{"name":"cutover","state":"WAITING","detail":"Auto-approve at 10-12-2026 05:00"}`
			if polls > 2 {
				state = "SUCCEEDED"
			}
			fmt.Fprintf(w, `{"data":{"node":{"state":%q,"message":"The database import into main needs an approval to load the file into the running database.","steps":[%s],"actions":{"approve":{"allowed":false}}}}}`, state, ask)
		default:
			t.Errorf("unexpected query %s", request.Query)
		}
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)
	printed, err := stderr(t, "", "database", "import", "imports/prod.sql.gz", "--environment", "acme/shop/magento/main", "--into-running")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Import: " + server.URL + "/acme/shop/magento/main/~/changes?change=gid%3A%2F%2Fdeployyy%2FDatabaseImportChange%2Fshop-main%2Fimport-1\n",
		" The database import into main needs an approval to load the file into the running database.\n",
		" Auto-approve at 10-12-2026 05:00\n",
	} {
		if !strings.Contains(printed, want) {
			t.Errorf("standard error lacks %q: %q", want, printed)
		}
	}
	if strings.Count(printed, "Auto-approve at 10-12-2026 05:00") != 1 {
		t.Errorf("the sentence of a step prints once: %q", printed)
	}
}

// The command prints the path of each environment below the scope, and refuses a list that is longer than one page.
func TestEnvironmentsListsEachPath(t *testing.T) {
	setHome(t)
	t.Setenv("DEPLOYYY_TOKEN", "token")
	more := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Variables map[string]any }
		json.NewDecoder(r.Body).Decode(&request)
		if got, _ := json.Marshal(request.Variables); string(got) != `{"app":null,"first":500,"project":"shop","team":"acme"}` {
			t.Errorf("scope: %s", got)
		}
		fmt.Fprintf(w, `{"data":{"viewer":{"teams":{"pageInfo":{"hasNextPage":false},"nodes":[{"slug":"acme","projects":{"pageInfo":{"hasNextPage":false},"nodes":[{"slug":"shop","apps":{"pageInfo":{"hasNextPage":%t},"nodes":[{"slug":"magento","environments":{"pageInfo":{"hasNextPage":false},"nodes":[
			{"branch":"main","level":"PROD","status":{"phase":"READY","url":"https://shop.deployyy.app"}},
			{"branch":"feature/cart","level":"EPHEMERAL","status":{"phase":"WAITING_FOR_BUILD","url":"https://cart--shop.deployyy.app"}}]}}]}}]}}]}}}}`, more)
	}))
	defer server.Close()
	t.Setenv("DEPLOYYY_API", server.URL)
	output, err := run(t, "", "environments", "acme/shop")
	want := "acme/shop/magento/main          production  ready              https://shop.deployyy.app\n" +
		"acme/shop/magento/feature/cart  preview     waiting for build  https://cart--shop.deployyy.app\n"
	if err != nil || output != want {
		t.Errorf("environments: %v\n%s", err, output)
	}
	more = true
	if _, err := run(t, "", "environments", "acme/shop"); err == nil || err.Error() != "acme/shop has more than 500 apps. Name an app" {
		t.Errorf("a long list: %v", err)
	}
}

// The help of the CLI is its documentation: each command explains itself, and each command that runs shows an example.
func TestEachCommandDocumentsItself(t *testing.T) {
	var check func(command *cobra.Command)
	check = func(command *cobra.Command) {
		if command.Hidden || command.Name() == "help" || command.Name() == "completion" {
			return
		}
		if command.Long == "" {
			t.Errorf("%q has no Long", command.CommandPath())
		}
		if command.Runnable() && strings.ContainsAny(command.Use, "<[") && command.Example == "" {
			t.Errorf("%q has no Example", command.CommandPath())
		}
		command.LocalFlags().VisitAll(func(flag *pflag.Flag) {
			if flag.Usage == "" {
				t.Errorf("%q has flag --%s without a description", command.CommandPath(), flag.Name)
			}
		})
		for _, child := range command.Commands() {
			check(child)
		}
	}
	check(rootCommand())
}
