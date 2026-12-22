package lex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ProcessAnalyzer runs an external morphological analyser as a subprocess and
// speaks a small line protocol to it.
//
// Why a process and not a library: plan2.md requires that jev-trans core stay
// standard-library-only and hold no large linguistic asset. Sudachi is a Python
// extension module, UniDic is normally reached through MeCab or a dedicated
// binary, and both ship dictionaries measured in hundreds of megabytes. Putting
// any of that behind a Go import would make the core neither dependency-free nor
// small, and would tie the build to a native toolchain. Over a pipe, the core
// needs only os/exec and JSON, and an environment that has no analyser installed
// simply falls back to the builtin one.
//
// The protocol is newline-delimited JSON in both directions:
//
//	request  {"text": "...", "profile": "modern"}
//	response {"backend":"sudachi","version":"0.8.2","dictionary":"core",
//	          "tokens":[{"surface":"...","lemma":"...","pos":["名詞"],
//	                      "start":0,"end":1,"unknown":false}]}
//
// One request per line, one response per line, and the backend is expected to
// keep running: spawning Sudachi costs roughly a second to import its dictionary,
// which per sentence would dominate the whole translation.

// ProcessConfig describes an external analyser.
type ProcessConfig struct {
	// Command is the executable. It is resolved through PATH unless it
	// contains a separator.
	Command string
	// Args are passed before the protocol stream.
	Args []string
	// Name is the label recorded in the trace.
	Name string
	// Version is recorded in the trace and should be pinned. plan2.md is
	// explicit that a Sudachi patch release can be a breaking change.
	Version string
	// Dictionary is recorded in the trace so a translation can be traced to the
	// lexicon that produced its analysis.
	Dictionary string
	// Profiles restricts which text profiles this backend claims.
	Profiles []Profile
	// Dir is the working directory for the process, which is how a MeCab or
	// UniDic backend finds its dictionary relative to itself.
	Dir string
	// Env replaces the child environment when non-nil.
	Env []string
	// StartupTimeout, when positive, bounds the first exchange after the
	// process is (re)started: that exchange is the handshake, since the
	// backend loads its dictionary before it can answer anything. The
	// effective deadline is the smaller of StartupTimeout and the request
	// timeout. Zero leaves the first exchange under the request timeout
	// alone.
	StartupTimeout time.Duration
	// RequestTimeout bounds one request/response exchange. It defaults to 30s
	// so a caller with no deadline of its own still cannot hang forever.
	RequestTimeout time.Duration
}

// ProcessAnalyzer is a MorphAnalyzer backed by a subprocess.
type ProcessAnalyzer struct {
	cfg ProcessConfig

	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   *bufio.Writer
	stdout  *bufio.Scanner
	stderr  *strings.Builder
	started bool
	ready   bool
	lastErr error
}

// scan reads one response line, giving up when ctx is done.
//
// bufio.Scanner.Scan blocks on the pipe with no way to interrupt it, so a
// backend that accepts a request and then never answers would hold the whole
// translation open indefinitely. The scan runs on its own goroutine and the
// caller selects; on timeout the process is killed rather than the goroutine
// abandoned, because a Scanner left blocked on a pipe that is still referenced
// is a leak on every subsequent request.
func (p *ProcessAnalyzer) scan(ctx context.Context) ([]byte, error) {
	type result struct {
		line []byte
		ok   bool
	}
	// The scanner is captured by value. Reading p.stdout inside the goroutine
	// races with reset() setting it to nil, and the race is real: the timeout
	// path resets while the abandoned goroutine is still inside Scan.
	sc := p.stdout
	ch := make(chan result, 1)
	go func() {
		if !sc.Scan() {
			ch <- result{ok: false}
			return
		}
		ch <- result{line: append([]byte(nil), sc.Bytes()...), ok: true}
	}()
	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("cancelled while waiting for the backend: %w", ctx.Err())
	case r := <-ch:
		if !r.ok {
			return nil, nil
		}
		return r.line, nil
	}
}

// NewProcessAnalyzer returns a backend. It does not start the process: a
// backend that is never asked for a profile must cost nothing.
func NewProcessAnalyzer(cfg ProcessConfig) *ProcessAnalyzer {
	if cfg.Name == "" {
		cfg.Name = cfg.Command
	}
	return &ProcessAnalyzer{cfg: cfg}
}

// Name implements MorphAnalyzer.
func (p *ProcessAnalyzer) Name() string { return p.cfg.Name }

// Version implements MorphAnalyzer.
func (p *ProcessAnalyzer) Version() string { return p.cfg.Version }

// Dictionary returns the dictionary label for the trace.
func (p *ProcessAnalyzer) Dictionary() string { return p.cfg.Dictionary }

// Supports implements MorphAnalyzer.
func (p *ProcessAnalyzer) Supports(pr Profile) bool {
	if len(p.cfg.Profiles) == 0 {
		return true
	}
	for _, c := range p.cfg.Profiles {
		if c == pr {
			return true
		}
	}
	return false
}

type processRequest struct {
	Text    string  `json:"text"`
	Profile Profile `json:"profile"`
}

type processResponse struct {
	Backend    string  `json:"backend"`
	Version    string  `json:"version"`
	Dictionary string  `json:"dictionary"`
	Error      string  `json:"error"`
	Tokens     []Token `json:"tokens"`
}

// Analyze implements MorphAnalyzer.
func (p *ProcessAnalyzer) Analyze(ctx context.Context, text string, pr Profile) (*Analysis, error) {
	if strings.TrimSpace(text) == "" {
		return &Analysis{Backend: p.cfg.Name, BackendVersion: p.cfg.Version,
			Dictionary: p.cfg.Dictionary, Profile: pr}, nil
	}
	// The lock is taken before the process is started, not after. Starting
	// outside it lets two concurrent requests each see started == false and
	// each launch a process; the second assignment to p.cmd/p.stdin then
	// orphans the first, and its scanner keeps reading a pipe nobody reads.
	// From an HTTP server two requests for the same backend arrive together
	// routinely, so this is not a theoretical window.
	p.mu.Lock()
	defer p.mu.Unlock()

	// Every exchange gets a deadline whether or not the caller supplied one.
	// A caller passing context.Background() would otherwise wait forever on a
	// backend that started and then stopped answering, which is the exact
	// failure a process boundary is supposed to contain.
	ctx, cancel := context.WithTimeout(ctx, p.exchangeTimeout())
	defer cancel()

	if err := p.startLocked(); err != nil {
		return nil, err
	}

	req := processRequest{Text: text, Profile: pr}
	line, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if _, err := p.stdin.Write(append(line, '\n')); err != nil {
		p.reset()
		return nil, fmt.Errorf("%s: write: %w", p.cfg.Name, err)
	}
	if err := p.stdin.Flush(); err != nil {
		p.reset()
		return nil, fmt.Errorf("%s: flush: %w", p.cfg.Name, err)
	}
	// A wedged backend must not wedge the translation. Scan blocks, so it runs
	// on a goroutine and the request context selects against it; a blocked
	// scan is left behind deliberately, because abandoning the process is the
	// only way to make a broken pipe safe to reuse.
	line, scanErr := p.scan(ctx)
	if scanErr != nil {
		p.reset()
		return nil, fmt.Errorf("%s: %w", p.cfg.Name, scanErr)
	}
	if line == nil {
		// The child died before answering. Its stderr is the only evidence, so
		// it is attached rather than discarded.
		// p.mu is already held here: Analyze takes it for the whole exchange, so
		// reading stderr under it again would deadlock on a non-reentrant mutex.
		detail := ""
		if p.stderr != nil && p.stderr.Len() > 0 {
			detail = ": " + strings.TrimSpace(p.stderr.String())
		}
		p.reset()
		if detail != "" {
			return nil, fmt.Errorf("%s: backend closed the stream (%s)", p.cfg.Name, detail)
		}
		if p.lastErr != nil {
			return nil, fmt.Errorf("%s: %w", p.cfg.Name, p.lastErr)
		}
		return nil, fmt.Errorf("%s: backend closed the stream", p.cfg.Name)
	}
	var resp processResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, fmt.Errorf("%s: malformed response: %w", p.cfg.Name, err)
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("%s: %s", p.cfg.Name, resp.Error)
	}
	if len(resp.Tokens) == 0 {
		return nil, fmt.Errorf("%s: returned no tokens for %d characters", p.cfg.Name, len(text))
	}
	out := &Analysis{
		Tokens:         resp.Tokens,
		Backend:        p.cfg.Name,
		BackendVersion: p.cfg.Version,
		Dictionary:     p.cfg.Dictionary,
		Profile:        pr,
	}
	if resp.Version != "" {
		out.BackendVersion = resp.Version
	}
	if resp.Dictionary != "" {
		out.Dictionary = resp.Dictionary
	}
	return out, nil
}

// Close stops the backend process.
func (p *ProcessAnalyzer) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopLocked()
}

// requestTimeout bounds one exchange once the backend is up.
func (p *ProcessAnalyzer) requestTimeout() time.Duration {
	t := p.cfg.RequestTimeout
	if t <= 0 {
		t = 30 * time.Second
	}
	return t
}

// exchangeTimeout bounds the exchange Analyze is about to run. The caller
// must hold p.mu. When the process is not running yet, this exchange doubles
// as the handshake, so a configured StartupTimeout caps it: a backend that
// cannot load its dictionary and answer once inside that budget is treated
// as failed to start, not as a slow request.
func (p *ProcessAnalyzer) exchangeTimeout() time.Duration {
	t := p.requestTimeout()
	running := p.started && p.cmd != nil && p.cmd.ProcessState == nil
	if !running {
		if st := p.cfg.StartupTimeout; st > 0 && st < t {
			t = st
		}
	}
	return t
}

// startLocked launches the backend. The caller must hold p.mu.
func (p *ProcessAnalyzer) startLocked() error {
	if p.started && p.cmd != nil && p.cmd.ProcessState == nil {
		return nil
	}
	// The process must NOT be created with CommandContext against a startup
	// timeout. CommandContext ties the child's whole lifetime to that context,
	// so a deferred cancel at the end of this function kills the backend before
	// it can answer a single request — which is exactly what happened, and it
	// surfaced as "backend closed the stream" with no stderr.
	//
	// StartupTimeout is therefore enforced by Analyze, which caps the first
	// exchange after a (re)start at that budget (see exchangeTimeout); scan()
	// kills the process when that context expires.
	cmd := exec.Command(p.cfg.Command, p.cfg.Args...)
	cmd.Dir = p.cfg.Dir
	if p.cfg.Env != nil {
		cmd.Env = p.cfg.Env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("%s: stdin: %w", p.cfg.Name, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("%s: stdout: %w", p.cfg.Name, err)
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: start %q: %w", p.cfg.Name, p.cfg.Command, err)
	}
	p.cmd = cmd
	p.stdin = bufio.NewWriter(stdin)
	p.stdout = sc
	p.stderr = &stderr
	p.started = true
	p.ready = true
	p.lastErr = nil
	return nil
}

func (p *ProcessAnalyzer) reset() {
	_ = p.stopLocked()
}

func (p *ProcessAnalyzer) stopLocked() error {
	if p.cmd == nil || p.cmd.Process == nil {
		p.started = false
		return nil
	}
	if p.stderr != nil && p.stderr.Len() > 0 && p.lastErr != nil {
		p.lastErr = fmt.Errorf("%w (%s)", p.lastErr, strings.TrimSpace(p.stderr.String()))
	}
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	_ = p.cmd.Wait()
	p.cmd = nil
	p.stdin = nil
	p.stdout = nil
	p.started = false
	return nil
}

// Available reports whether the command exists on PATH, so a configuration can
// be reported accurately rather than failing on first use.
func Available(command string) bool {
	if command == "" {
		return false
	}
	if strings.ContainsRune(command, os.PathSeparator) {
		st, err := os.Stat(command)
		return err == nil && !st.IsDir()
	}
	_, err := exec.LookPath(command)
	return err == nil
}

// --- Sudachi backend ------------------------------------------------------

// SudachiConfig describes the Sudachi backend.
//
// The command defaults to the reference adapter shipped in tools/, which wraps
// sudachipy.
//
// The version is pinned and recorded rather than discovered. The earlier pin
// said sudachipy-0.8.2, which does not exist: 0.8.2 is the Java Sudachi
// release, and SudachiPy's current stable is 0.7.0, which does read a V1
// SudachiDict. An invented version number is worse than none, because it makes
// a reproducibility claim that cannot be checked.
func SudachiConfig(dictionary string) ProcessConfig {
	dict := dictionary
	if dict == "" {
		dict = "core"
	}
	adapter := ResolveAdapter()
	if adapter == "" {
		// Nothing found near the executable or the working directory. Keep
		// the repository-relative name so the eventual start error names
		// the file that is missing instead of failing on an empty argument;
		// it only resolves when the working directory is the repository
		// root, which is why ResolveAdapter is tried first.
		adapter = "tools/sudachi_backend.py"
	}
	return ProcessConfig{
		Command:    "python3",
		Args:       []string{adapter},
		Name:       "sudachi",
		Version:    "sudachipy-0.7.0",
		Dictionary: "sudachidict-" + dict,
		// ProfileAuto is a request-side concept, not a capability: the
		// registry resolves it to a concrete profile before asking. Listing it
		// here would make every backend claim every profile.
		Profiles: []Profile{
			ProfileModern, ProfileModernLiterary,
		},
	}
}

// ResolveAdapter finds the Sudachi reference adapter.
//
// A relative path cannot be used: the process inherits whatever working
// directory its parent had, and under `go test` that is the package directory
// rather than the repository root. python3 then exits before reading a line,
// the pipe closes, and the failure surfaces as "backend closed the stream"
// instead of naming the file that was missing.
//
// The search order is: the JEV_SUDACHI_ADAPTER override, then the directory
// holding the running executable and its parents, then the working directory
// and its parents. Returns "" when nothing is found.
func ResolveAdapter() string {
	const rel = "tools/sudachi_backend.py"
	if p := os.Getenv("JEV_SUDACHI_ADAPTER"); p != "" {
		// An explicit override is authoritative. Returning some other
		// adapter when the configured path is wrong would silently analyse
		// with a backend the operator did not choose; returning the path
		// as given makes the start error name it.
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	var roots []string
	if exe, err := os.Executable(); err == nil {
		roots = append(roots, filepath.Dir(exe))
	}
	if wd, err := os.Getwd(); err == nil {
		roots = append(roots, wd)
	}
	for _, root := range roots {
		dir := root
		for range 6 {
			cand := filepath.Join(dir, rel)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return ""
}
