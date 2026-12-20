package config

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// llamaServerPortEnv is the environment variable llama-server reads as the
// default for --port. A model that sets it would keep listening on the source
// port no matter what the rewritten command says.
const llamaServerPortEnv = "LLAMA_ARG_PORT"

// replicaPortArg locates the --port value inside a sanitized argument list.
type replicaPortArg struct {
	index  int
	inline bool
}

// ReplicaCommands derives an optional second launch configuration for each
// enabled model, keeping the logical model ID but moving the process to a free
// port. Requests can then be served concurrently by a second copy of the same
// model without registering a new public model ID.
//
// A model is eligible only when its command runs llama-server directly and
// declares exactly one explicit --port (in either "--port N" or "--port=N"
// form) that matches the port of a loopback proxy URL. Its cmdStop must stay
// safe for a second process. Models are processed in sorted ID order and ports
// are allocated from startPort upward, skipping every proxy or listening port
// already present in models (enabled or not) and every port allocated earlier
// in the same call, so the result is deterministic. Only Cmd and Proxy differ
// from the source model; models is not modified.
func ReplicaCommands(models map[string]ModelConfig, enabled []string, startPort int) (map[string]ModelConfig, error) {
	replicas := make(map[string]ModelConfig, len(enabled))
	if len(enabled) == 0 {
		return replicas, nil
	}
	if startPort < 1 || startPort > 65535 {
		return nil, fmt.Errorf("replica start port %d is outside 1-65535", startPort)
	}

	ids := append([]string(nil), enabled...)
	sort.Strings(ids)
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			return nil, fmt.Errorf("model %s is enabled for a replica more than once", ids[i])
		}
	}

	used := existingPorts(models)
	for _, id := range ids {
		model, ok := models[id]
		if !ok {
			return nil, fmt.Errorf("model %s: replica enabled but model is not configured", id)
		}
		args, portArg, err := replicaSource(id, model)
		if err != nil {
			return nil, err
		}
		port, err := allocatePort(used, startPort)
		if err != nil {
			return nil, fmt.Errorf("model %s: %w", id, err)
		}
		cmd, err := rewriteCommandPort(args, portArg, port)
		if err != nil {
			return nil, fmt.Errorf("model %s: %w", id, err)
		}
		proxy, err := rewriteProxyPort(model.Proxy, port)
		if err != nil {
			return nil, fmt.Errorf("model %s: %w", id, err)
		}
		model.Cmd = cmd
		model.Proxy = proxy
		replicas[id] = model
	}
	return replicas, nil
}

// PlacementReplicaCommands performs the startup preflight for models that
// request a second placement process, and returns their derived commands.
func PlacementReplicaCommands(models map[string]ModelConfig, startPort int) (map[string]ModelConfig, error) {
	var enabled []string
	for id, model := range models {
		if model.Placement != nil && model.Placement.MaxReplicas >= 2 {
			enabled = append(enabled, id)
		}
	}
	return ReplicaCommands(models, enabled, startPort)
}

// replicaSource validates that model can run as a port-rewritten clone and
// returns its arguments plus the --port location to rewrite.
func replicaSource(id string, model ModelConfig) ([]string, replicaPortArg, error) {
	args, err := model.SanitizedCommand()
	if err != nil {
		return nil, replicaPortArg{}, fmt.Errorf("model %s: replica requires a parseable cmd: %w", id, err)
	}
	if !isLlamaServerCommand(args[0]) {
		return nil, replicaPortArg{}, fmt.Errorf("model %s: replica requires a direct llama-server cmd, got %q", id, args[0])
	}

	var found []replicaPortArg
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--port":
			if i+1 >= len(args) {
				return nil, replicaPortArg{}, fmt.Errorf("model %s: --port is missing its value", id)
			}
			found = append(found, replicaPortArg{index: i + 1})
			i++
		case strings.HasPrefix(args[i], "--port="):
			found = append(found, replicaPortArg{index: i, inline: true})
		}
	}
	if len(found) != 1 {
		return nil, replicaPortArg{}, fmt.Errorf("model %s: replica requires exactly one explicit --port, found %d", id, len(found))
	}

	rawPort := args[found[0].index]
	if found[0].inline {
		rawPort = strings.TrimPrefix(rawPort, "--port=")
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		return nil, replicaPortArg{}, fmt.Errorf("model %s: invalid --port %q", id, rawPort)
	}

	proxy, err := url.Parse(model.Proxy)
	if err != nil {
		return nil, replicaPortArg{}, fmt.Errorf("model %s: invalid proxy URL %q: %w", id, model.Proxy, err)
	}
	if host := proxy.Hostname(); host == "" || !isLoopbackHost(host) {
		return nil, replicaPortArg{}, fmt.Errorf("model %s: replica requires a loopback proxy, got %q", id, model.Proxy)
	}
	proxyPort, err := strconv.Atoi(proxy.Port())
	if err != nil || proxyPort != port {
		return nil, replicaPortArg{}, fmt.Errorf("model %s: proxy %q does not listen on --port %d", id, model.Proxy, port)
	}

	for _, entry := range model.Env {
		if key, _, ok := llamaServerPortEnvEntry(entry); ok {
			return nil, replicaPortArg{}, fmt.Errorf("model %s: env %s overrides the replica port; remove it or disable the replica", id, key)
		}
	}
	if err := validateReplicaCmdStop(id, model.CmdStop); err != nil {
		return nil, replicaPortArg{}, err
	}
	return args, found[0], nil
}

// existingPorts collects every explicit proxy port, command port and
// llama-server port override declared by any model.
func existingPorts(models map[string]ModelConfig) map[int]struct{} {
	used := make(map[int]struct{})
	add := func(port int) {
		if port >= 1 && port <= 65535 {
			used[port] = struct{}{}
		}
	}
	for _, model := range models {
		if proxy, err := url.Parse(model.Proxy); err == nil {
			if port, err := strconv.Atoi(proxy.Port()); err == nil {
				add(port)
			}
		}
		if args, err := model.SanitizedCommand(); err == nil {
			for _, port := range commandPorts(args) {
				add(port)
			}
		}
		for _, entry := range model.Env {
			if _, value, ok := llamaServerPortEnvEntry(entry); ok {
				if port, err := strconv.Atoi(value); err == nil {
					add(port)
				}
			}
		}
	}
	return used
}

// commandPorts returns every numeric --port value in args, ignoring malformed
// ones because this runs over unrelated models.
func commandPorts(args []string) []int {
	var ports []int
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--port":
			if i+1 < len(args) {
				if port, err := strconv.Atoi(args[i+1]); err == nil {
					ports = append(ports, port)
				}
				i++
			}
		case strings.HasPrefix(args[i], "--port="):
			if port, err := strconv.Atoi(strings.TrimPrefix(args[i], "--port=")); err == nil {
				ports = append(ports, port)
			}
		}
	}
	return ports
}

// llamaServerPortEnvEntry returns the key and value of an LLAMA_ARG_PORT
// entry, if entry sets that variable.
func llamaServerPortEnvEntry(entry string) (key, value string, ok bool) {
	key, value, ok = strings.Cut(entry, "=")
	if !ok {
		return "", "", false
	}
	key = strings.TrimSpace(key)
	if !strings.EqualFold(key, llamaServerPortEnv) {
		return "", "", false
	}
	return key, strings.TrimSpace(value), true
}

// isLlamaServerCommand reports whether executable is llama-server itself,
// rather than a wrapper or another program whose name merely contains it.
func isLlamaServerCommand(executable string) bool {
	base := filepath.Base(executable)
	return strings.EqualFold(base, "llama-server") || strings.EqualFold(base, "llama-server.exe")
}

// isLoopbackHost reports whether host names the local machine without doing
// DNS resolution, which config loading must avoid.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// killSignalPattern matches a signal operand such as -TERM, -9 or --SIGKILL.
var killSignalPattern = regexp.MustCompile(`^-{1,2}[A-Za-z0-9+]+$`)

// validateReplicaCmdStop accepts only stop commands that target the replica
// PID, never a process name or port shared with the original.
func validateReplicaCmdStop(id, cmdStop string) error {
	if strings.TrimSpace(cmdStop) == "" {
		return nil
	}
	if !isSafeReplicaCmdStop(cmdStop) {
		return fmt.Errorf("model %s: custom cmdStop must be a PID-only stop command such as \"kill ${PID}\" or \"taskkill /f /t /pid ${PID}\"", id)
	}
	return nil
}

func isSafeReplicaCmdStop(cmdStop string) bool {
	args, err := SanitizeCommand(cmdStop)
	if err != nil || len(args) < 2 {
		return false
	}
	switch strings.ToLower(filepath.Base(args[0])) {
	case "kill", "kill.exe":
		return safeKillStopArgs(args[1:])
	case "taskkill", "taskkill.exe":
		return safeTaskkillStopArgs(args[1:])
	default:
		return false
	}
}

func safeKillStopArgs(args []string) bool {
	if len(args) == 0 || args[len(args)-1] != "${PID}" {
		return false
	}
	switch signal := args[:len(args)-1]; {
	case len(signal) == 0:
		return true
	case len(signal) == 1:
		return signal[0] != "-s" && killSignalPattern.MatchString(signal[0])
	case len(signal) == 2:
		return signal[0] == "-s" && killSignalPattern.MatchString("-"+signal[1])
	default:
		return false
	}
}

func safeTaskkillStopArgs(args []string) bool {
	if len(args) < 2 || args[len(args)-1] != "${PID}" || !strings.EqualFold(args[len(args)-2], "/pid") {
		return false
	}
	seen := make(map[string]bool)
	for _, arg := range args[:len(args)-2] {
		flag := strings.ToLower(arg)
		if (flag != "/f" && flag != "/t") || seen[flag] {
			return false
		}
		seen[flag] = true
	}
	return true
}

// allocatePort reserves the first free port at or above startPort.
func allocatePort(used map[int]struct{}, startPort int) (int, error) {
	for port := startPort; port <= 65535; port++ {
		if _, taken := used[port]; !taken {
			used[port] = struct{}{}
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free replica port at or above %d", startPort)
}

// rewriteCommandPort returns the command with only its --port value changed.
func rewriteCommandPort(args []string, portArg replicaPortArg, port int) (string, error) {
	rewritten := append([]string(nil), args...)
	if portArg.inline {
		rewritten[portArg.index] = "--port=" + strconv.Itoa(port)
	} else {
		rewritten[portArg.index] = strconv.Itoa(port)
	}
	return joinCommandArgs(rewritten)
}

// rewriteProxyPort changes only the port of the proxy URL.
func rewriteProxyPort(raw string, port int) (string, error) {
	proxy, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid proxy URL %q: %w", raw, err)
	}
	if proxy.Hostname() == "" {
		return "", fmt.Errorf("proxy URL %q has no host", raw)
	}
	separator := strings.LastIndex(proxy.Host, ":")
	if separator < 0 || proxy.Port() == "" {
		return "", fmt.Errorf("proxy URL %q has no port", raw)
	}
	proxy.Host = proxy.Host[:separator+1] + strconv.Itoa(port)
	return proxy.String(), nil
}

// joinCommandArgs renders args as a command SanitizeCommand parses back to the
// same argument list, quoting anything the shell would otherwise split.
func joinCommandArgs(args []string) (string, error) {
	quoted := make([]string, len(args))
	for i, arg := range args {
		if strings.ContainsAny(arg, "\x00\n\r") {
			return "", fmt.Errorf("cannot rewrite cmd: argument %q contains a control character", arg)
		}
		if runtime.GOOS == "windows" {
			quoted[i] = quoteWindowsArg(arg)
		} else {
			quoted[i] = quotePosixArg(arg)
		}
	}
	cmd := strings.Join(quoted, " ")
	roundTrip, err := SanitizeCommand(cmd)
	if err != nil {
		return "", fmt.Errorf("cannot rewrite cmd: %w", err)
	}
	if !slices.Equal(roundTrip, args) {
		return "", fmt.Errorf("cannot rewrite cmd without changing its arguments")
	}
	return cmd, nil
}

const posixSafeChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_@%+=:,./-"

// quotePosixArg single-quotes arg when it contains characters the POSIX
// splitter would treat specially.
func quotePosixArg(arg string) string {
	if arg != "" && strings.IndexFunc(arg, func(r rune) bool { return !strings.ContainsRune(posixSafeChars, r) }) == -1 {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

// quoteWindowsArg applies the double-quote and backslash rules the Windows
// splitter reverses.
func quoteWindowsArg(arg string) string {
	if arg != "" && !strings.ContainsAny(arg, " \t\r\n\"") && !strings.HasSuffix(arg, `\`) {
		return arg
	}
	var b strings.Builder
	b.WriteByte('"')
	backslashes := 0
	for _, r := range arg {
		switch r {
		case '\\':
			backslashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, 2*backslashes+1))
			b.WriteByte('"')
			backslashes = 0
		default:
			b.WriteString(strings.Repeat(`\`, backslashes))
			backslashes = 0
			b.WriteRune(r)
		}
	}
	b.WriteString(strings.Repeat(`\`, 2*backslashes))
	b.WriteByte('"')
	return b.String()
}
