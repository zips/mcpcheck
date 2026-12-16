// mcpcheck starts an MCP server, talks to it the way a client would, and
// reports what a model will actually see: the tools, what is wrong with their
// definitions, and how much context they take up.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const version = "0.1.0"

// The protocol revision this client asks for. Servers answer with the one they speak.
const protocolVersion = "2025-11-25"

type Finding struct {
	Level   string `json:"level"` // "error" or "warning"
	Tool    string `json:"tool,omitempty"`
	Message string `json:"message"`
}

type Tool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title,omitempty"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"inputSchema,omitempty"`
	OutputSchema json.RawMessage `json:"outputSchema,omitempty"`
	Annotations  json.RawMessage `json:"annotations,omitempty"`
}

type ToolReport struct {
	Name       string   `json:"name"`
	Parameters []string `json:"parameters"`
	Required   []string `json:"required"`
	Tokens     int      `json:"tokens"`
}

type Report struct {
	Server       string          `json:"server"`
	Version      string          `json:"version"`
	Protocol     string          `json:"protocol"`
	Capabilities []string        `json:"capabilities"`
	StartupMs    int64           `json:"startup_ms"`
	Tools        []ToolReport    `json:"tools"`
	Tokens       int             `json:"tokens"`
	Findings     []Finding       `json:"findings"`
	Call         json.RawMessage `json:"call,omitempty"`
	CallMs       int64           `json:"call_ms,omitempty"`
}

// A client speaks JSON-RPC over a server's standard input and output, one message per line.
type client struct {
	in      io.Writer
	lines   chan []byte // closed when the server's output ends
	nextID  int
	timeout time.Duration
}

func newClient(in io.Writer, out io.Reader, timeout time.Duration) *client {
	c := &client{in: in, lines: make(chan []byte, 16), timeout: timeout}
	go func() {
		defer close(c.lines)
		reader := bufio.NewReaderSize(out, 1<<20)
		for {
			line, err := reader.ReadBytes('\n')
			if len(strings.TrimSpace(string(line))) > 0 {
				c.lines <- line
			}
			if err != nil {
				return
			}
		}
	}()
	return c
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("%s (code %d)", e.Message, e.Code) }

type message struct {
	ID     *json.RawMessage `json:"id"`
	Method string           `json:"method"`
	Result json.RawMessage  `json:"result"`
	Error  *rpcError        `json:"error"`
}

func (c *client) send(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = c.in.Write(append(data, '\n'))
	return err
}

func (c *client) notify(method string) error {
	return c.send(map[string]any{"jsonrpc": "2.0", "method": method})
}

// call sends a request and waits for its answer. Notifications and requests
// from the server that arrive in between are skipped; requests get a
// "method not found" answer so the server is not left waiting.
func (c *client) call(method string, params any) (json.RawMessage, error) {
	c.nextID++
	id := c.nextID
	request := map[string]any{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		request["params"] = params
	}
	if err := c.send(request); err != nil {
		return nil, fmt.Errorf("could not write to the server: %w", err)
	}
	deadline := time.After(c.timeout)
	for {
		select {
		case line, open := <-c.lines:
			if !open {
				return nil, fmt.Errorf("the server closed its output before answering %s", method)
			}
			var m message
			if err := json.Unmarshal(line, &m); err != nil {
				return nil, fmt.Errorf("the server wrote something that is not JSON to standard output: %q (logs belong on standard error)", clip(strings.TrimSpace(string(line)), 80))
			}
			if m.Method != "" {
				if m.ID != nil {
					_ = c.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": rpcError{Code: -32601, Message: "method not found"}})
				}
				continue
			}
			if m.ID == nil || string(*m.ID) != fmt.Sprint(id) {
				continue
			}
			if m.Error != nil {
				return nil, m.Error
			}
			return m.Result, nil
		case <-deadline:
			return nil, fmt.Errorf("no answer to %s within %s", method, c.timeout)
		}
	}
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// tokens is a rough size: about four characters per token.
func tokens(v any) int {
	data, _ := json.Marshal(v)
	return (len(data) + 3) / 4
}

var (
	specName   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)
	strictName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
)

// lint checks one tool definition and describes its parameters.
func lint(tool Tool) (ToolReport, []Finding) {
	report := ToolReport{Name: tool.Name, Parameters: []string{}, Required: []string{}, Tokens: tokens(tool)}
	var findings []Finding
	label := tool.Name
	if label == "" {
		label = "(unnamed)"
	}
	add := func(level, format string, args ...any) {
		findings = append(findings, Finding{Level: level, Tool: label, Message: fmt.Sprintf(format, args...)})
	}

	switch {
	case tool.Name == "":
		add("error", "the tool has no name")
	case !specName.MatchString(tool.Name):
		add("error", "the name must be 1 to 128 characters from A-Z, a-z, 0-9, underscore, hyphen and dot")
	case !strictName.MatchString(tool.Name):
		add("warning", "the name is valid, but some model APIs only accept up to 64 characters from A-Z, a-z, 0-9, underscore and hyphen")
	}

	description := strings.TrimSpace(tool.Description)
	switch {
	case description == "":
		add("warning", "no description: the model has only the name to decide when to use it")
	case len(description) < 20:
		add("warning", "the description is very short (%q): say what it does and when to use it", description)
	case len(description) > 1024:
		add("warning", "the description is %d characters; it is sent with every request", len(description))
	}

	var schema map[string]json.RawMessage
	if len(tool.InputSchema) == 0 || string(tool.InputSchema) == "null" {
		add("error", "inputSchema is missing; a tool with no parameters still needs {\"type\": \"object\"}")
		return report, findings
	}
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		add("error", "inputSchema is not a JSON object")
		return report, findings
	}
	var kind string
	_ = json.Unmarshal(schema["type"], &kind)
	if kind != "object" {
		add("error", "inputSchema must have \"type\": \"object\"")
	}

	var properties map[string]json.RawMessage
	if raw, ok := schema["properties"]; ok {
		if err := json.Unmarshal(raw, &properties); err != nil {
			add("error", "inputSchema.properties is not an object")
		}
	}
	for name := range properties {
		report.Parameters = append(report.Parameters, name)
	}
	sort.Strings(report.Parameters)
	for _, name := range report.Parameters {
		var property map[string]json.RawMessage
		if err := json.Unmarshal(properties[name], &property); err != nil {
			continue // a boolean schema; nothing to describe
		}
		var text string
		_ = json.Unmarshal(property["description"], &text)
		if strings.TrimSpace(text) == "" {
			add("warning", "parameter %q has no description", name)
		}
		described := false
		for _, key := range []string{"type", "enum", "const", "anyOf", "oneOf", "allOf", "$ref"} {
			if _, ok := property[key]; ok {
				described = true
			}
		}
		if !described {
			add("warning", "parameter %q has no type, so any value is accepted", name)
		}
	}

	if raw, ok := schema["required"]; ok {
		if err := json.Unmarshal(raw, &report.Required); err != nil {
			add("error", "inputSchema.required is not a list of names")
			report.Required = []string{}
		}
	}
	for _, name := range report.Required {
		if _, ok := properties[name]; !ok {
			add("error", "%q is required but is not defined in properties", name)
		}
	}
	return report, findings
}

func keys(raw json.RawMessage) []string {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// inspect runs the whole conversation: handshake, tool listing, checks, and an optional call.
func inspect(c *client, callTool string, callArgs json.RawMessage) (*Report, error) {
	report := &Report{Tools: []ToolReport{}, Findings: []Finding{}}
	started := time.Now()
	raw, err := c.call("initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "mcpcheck", "version": version},
	})
	if err != nil {
		return nil, err
	}
	report.StartupMs = time.Since(started).Milliseconds()
	var init struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Capabilities    json.RawMessage `json:"capabilities"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(raw, &init); err != nil {
		return nil, fmt.Errorf("the answer to initialize is not an object")
	}
	report.Server, report.Version, report.Protocol = init.ServerInfo.Name, init.ServerInfo.Version, init.ProtocolVersion
	report.Capabilities = keys(init.Capabilities)
	if report.Protocol == "" {
		report.Findings = append(report.Findings, Finding{Level: "error", Message: "the answer to initialize has no protocolVersion"})
	}
	if report.Server == "" {
		report.Findings = append(report.Findings, Finding{Level: "warning", Message: "the server did not give its name in serverInfo"})
	}
	if err := c.notify("notifications/initialized"); err != nil {
		return nil, err
	}

	hasTools := false
	for _, capability := range report.Capabilities {
		hasTools = hasTools || capability == "tools"
	}
	if !hasTools {
		report.Findings = append(report.Findings, Finding{Level: "warning", Message: "the server does not declare the tools capability, so clients will not ask it for tools"})
		return report, nil
	}

	seen := map[string]bool{}
	cursor := ""
	for page := 0; page < 100; page++ {
		var params any
		if cursor != "" {
			params = map[string]any{"cursor": cursor}
		}
		raw, err := c.call("tools/list", params)
		if err != nil {
			return nil, err
		}
		var list struct {
			Tools      []Tool `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("the answer to tools/list is not in the expected shape: %v", err)
		}
		for _, tool := range list.Tools {
			toolReport, findings := lint(tool)
			if seen[tool.Name] {
				findings = append(findings, Finding{Level: "error", Tool: tool.Name, Message: "another tool has the same name"})
			}
			seen[tool.Name] = true
			report.Tools = append(report.Tools, toolReport)
			report.Findings = append(report.Findings, findings...)
			report.Tokens += toolReport.Tokens
		}
		if list.NextCursor == "" || list.NextCursor == cursor {
			break
		}
		cursor = list.NextCursor
	}
	if len(report.Tools) == 0 {
		report.Findings = append(report.Findings, Finding{Level: "warning", Message: "the server lists no tools"})
	}

	if callTool != "" {
		if !seen[callTool] {
			return report, fmt.Errorf("the server has no tool named %q", callTool)
		}
		if len(callArgs) == 0 {
			callArgs = json.RawMessage(`{}`)
		}
		began := time.Now()
		result, err := c.call("tools/call", map[string]any{"name": callTool, "arguments": callArgs})
		report.CallMs = time.Since(began).Milliseconds()
		if err != nil {
			return report, fmt.Errorf("calling %s failed: %w", callTool, err)
		}
		report.Call = result
		var outcome struct {
			IsError bool `json:"isError"`
		}
		_ = json.Unmarshal(result, &outcome)
		if outcome.IsError {
			report.Findings = append(report.Findings, Finding{Level: "error", Tool: callTool, Message: "the call returned isError: true"})
		}
	}
	return report, nil
}

func count(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func (r *Report) counts() (errorsFound, warnings int) {
	for _, f := range r.Findings {
		if f.Level == "error" {
			errorsFound++
		} else {
			warnings++
		}
	}
	return
}

func printText(w io.Writer, r *Report) {
	name := r.Server
	if name == "" {
		name = "(unnamed server)"
	}
	if r.Version != "" {
		name += " " + r.Version
	}
	fmt.Fprintf(w, "%s\n  protocol %s, started in %d ms, offers: %s\n\n", name, r.Protocol, r.StartupMs, strings.Join(r.Capabilities, ", "))
	width := 0
	for _, t := range r.Tools {
		if len(t.Name) > width {
			width = len(t.Name)
		}
		if t.Name == "" && width < 9 {
			width = 9
		}
	}
	for _, t := range r.Tools {
		required := map[string]bool{}
		for _, name := range t.Required {
			required[name] = true
		}
		parts := make([]string, 0, len(t.Parameters))
		for _, p := range t.Parameters {
			if !required[p] {
				p += "?"
			}
			parts = append(parts, p)
		}
		name := t.Name
		if name == "" {
			name = "(unnamed)"
		}
		fmt.Fprintf(w, "  %-*s  %5d tokens  (%s)\n", width, name, t.Tokens, strings.Join(parts, ", "))
	}
	if len(r.Tools) > 0 {
		fmt.Fprintf(w, "\n  %s, about %d tokens of context in every request\n", count(len(r.Tools), "tool"), r.Tokens)
	}
	if len(r.Findings) > 0 {
		fmt.Fprintln(w)
	}
	for _, f := range r.Findings {
		where := ""
		if f.Tool != "" {
			where = f.Tool + ": "
		}
		fmt.Fprintf(w, "  %-7s %s%s\n", f.Level, where, f.Message)
	}
	if len(r.Call) > 0 {
		var pretty any
		_ = json.Unmarshal(r.Call, &pretty)
		data, _ := json.MarshalIndent(pretty, "  ", "  ")
		fmt.Fprintf(w, "\n  call answered in %d ms:\n  %s\n", r.CallMs, data)
	}
	errorsFound, warnings := r.counts()
	fmt.Fprintf(w, "\n%s, %s\n", count(errorsFound, "error"), count(warnings, "warning"))
}

const usage = `mcpcheck starts an MCP server and checks what a model will see.

usage: mcpcheck [options] -- command [arguments]

  --json            print the report as JSON
  --strict          exit 1 on warnings as well as errors
  --timeout 30s     how long to wait for each answer
  --call TOOL       also call this tool and show the result
  --args JSON       arguments for --call (default {})
  --version         print the version

example: mcpcheck -- npx -y github:zips/seo-mcp
`

// lockedWriter lets the server's own error output and mcpcheck's messages share one destination.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func run(args []string, stdout, errOut io.Writer) int {
	stderr := &lockedWriter{w: errOut}
	flags := flag.NewFlagSet("mcpcheck", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	asJSON := flags.Bool("json", false, "")
	strict := flags.Bool("strict", false, "")
	timeout := flags.Duration("timeout", 30*time.Second, "")
	callTool := flags.String("call", "", "")
	callArgs := flags.String("args", "", "")
	showVersion := flags.Bool("version", false, "")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		}
		fmt.Fprintf(stderr, "mcpcheck: %v\n\n%s", err, usage)
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, "mcpcheck", version)
		return 0
	}
	command := flags.Args()
	if len(command) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if *callArgs != "" {
		var object map[string]any
		if err := json.Unmarshal([]byte(*callArgs), &object); err != nil {
			fmt.Fprintln(stderr, "mcpcheck: --args must be a JSON object, for example '{\"query\": \"hello\"}'")
			return 2
		}
		if *callTool == "" {
			fmt.Fprintln(stderr, "mcpcheck: --args needs --call")
			return 2
		}
	}

	process := exec.Command(command[0], command[1:]...)
	process.Stderr = stderr
	in, err := process.StdinPipe()
	if err != nil {
		fmt.Fprintf(stderr, "mcpcheck: %v\n", err)
		return 1
	}
	out, err := process.StdoutPipe()
	if err != nil {
		fmt.Fprintf(stderr, "mcpcheck: %v\n", err)
		return 1
	}
	if err := process.Start(); err != nil {
		fmt.Fprintf(stderr, "mcpcheck: could not start %s: %v\n", command[0], err)
		return 1
	}
	defer func() {
		_ = in.Close()
		done := make(chan struct{})
		go func() { _ = process.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			_ = process.Process.Kill()
			<-done
		}
	}()

	report, err := inspect(newClient(in, out, *timeout), *callTool, json.RawMessage(*callArgs))
	if report != nil {
		if *asJSON {
			data, _ := json.MarshalIndent(report, "", "  ")
			fmt.Fprintln(stdout, string(data))
		} else {
			printText(stdout, report)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "mcpcheck: %v\n", err)
		return 1
	}
	errorsFound, warnings := report.counts()
	if errorsFound > 0 || (*strict && warnings > 0) {
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
