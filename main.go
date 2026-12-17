// agentsweep: find and kill processes left behind by AI coding agents (macOS).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type proc struct {
	pid, ppid, pgid, uid int
	stat, start, cmd     string
}

type marker struct{ agent, name, prefix string }

// Env markers, matched as " NAME=prefix" in `ps eww` output (names only; values are never stored or printed).
// OBSERVED = seen in a real process environment on this machine. The claude process itself does NOT carry
// them; only children of its tool shells do, so the agent process itself is recognised by command name.
// ps eww cannot read the env of SIP-protected binaries (/bin/sh, /bin/sleep): those need the snapshot.
var markers = []marker{
	{"claude", "CLAUDECODE", ""},             // OBSERVED
	{"claude", "CLAUDE_CODE_ENTRYPOINT", ""}, // OBSERVED
	{"claude", "AI_AGENT", "claude-code"},    // OBSERVED
	{"codex", "CODEX_THREAD_ID", ""},         // UNVERIFIED: only a string in the codex binary
	{"opencode", "OPENCODE_CLIENT", ""},      // UNVERIFIED: only a string in the opencode binary
	// gemini, aider, cursor-agent: no known marker; linked by command name/snapshot only
}

var builtin = []string{"claude", "codex", "opencode", "gemini", "aider", "cursor-agent"}

type entry struct {
	PID     int       `json:"pid"`
	Start   string    `json:"start"`
	Command string    `json:"command"`
	Agent   string    `json:"agent"`
	Seen    time.Time `json:"seen"`
}

type names []string

func (n *names) String() string     { return strings.Join(*n, ",") }
func (n *names) Set(v string) error { *n = append(*n, v); return nil }

type cand struct {
	p           *proc
	agent, link string
	ports       []string
	cpu         float64
	skip        string
	targets     []*proc
	left        []int
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "agentsweep:", err)
	os.Exit(1)
}

// run returns stdout; a non-zero exit (ps -p / lsof with no match) yields empty output, not an error.
func run(name string, args ...string) string {
	c := exec.Command(name, args...)
	c.Env = append(os.Environ(), "LC_ALL=C")
	out, err := c.Output()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		fatal(err)
	}
	return string(out)
}

func psTable(sel ...string) map[int]*proc {
	if len(sel) == 0 {
		sel = []string{"-ax"}
	}
	out := run("ps", append(sel, "-ww", "-o", "pid=,ppid=,pgid=,uid=,stat=,lstart=,command=")...)
	t := map[int]*proc{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 11 {
			continue
		}
		var n [4]int
		var err error
		for i := range n {
			if n[i], err = strconv.Atoi(f[i]); err != nil {
				break
			}
		}
		if err == nil {
			t[n[0]] = &proc{n[0], n[1], n[2], n[3], f[4], strings.Join(f[5:10], " "), strings.Join(f[10:], " ")}
		}
	}
	if len(sel) == 1 && sel[0] == "-ax" && len(t) == 0 {
		fatal(errors.New("ps returned no processes"))
	}
	return t
}

// shortcut: cumulative CPU time parsed as [h:]m:s.cs; day-prefixed values (>24h CPU) read as 0, fine for a 2s delta.
func cpuTimes() map[int]float64 {
	m := map[int]float64{}
	for _, l := range strings.Split(run("ps", "-axo", "pid=,time="), "\n") {
		f := strings.Fields(l)
		if len(f) != 2 {
			continue
		}
		pid, err := strconv.Atoi(f[0])
		if err != nil {
			continue
		}
		s := 0.0
		for _, p := range strings.Split(f[1], ":") {
			v, _ := strconv.ParseFloat(p, 64)
			s = s*60 + v
		}
		m[pid] = s
	}
	return m
}

func listeners() map[int][]string {
	m := map[int][]string{}
	pid := 0
	for _, l := range strings.Split(run("lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-Fpn"), "\n") {
		if len(l) < 2 {
			continue
		}
		switch l[0] {
		case 'p':
			pid, _ = strconv.Atoi(l[1:])
		case 'n':
			if port := l[strings.LastIndex(l, ":")+1:]; !slices.Contains(m[pid], port) {
				m[pid] = append(m[pid], port)
			}
		}
	}
	return m
}

// agentOf matches the executable basename (or the script basename when run through an interpreter).
func agentOf(p *proc, agents []string) string {
	f := strings.Fields(p.cmd)
	if len(f) == 0 {
		return ""
	}
	n := []string{filepath.Base(f[0])}
	if len(f) > 1 && (strings.Contains(" sh bash zsh node bun deno ruby perl env ", " "+n[0]+" ") || strings.HasPrefix(n[0], "python")) {
		n = append(n, filepath.Base(f[1]))
	}
	for _, x := range n {
		if slices.Contains(agents, x) {
			return x
		}
	}
	return ""
}

func ancestry(t map[int]*proc, p *proc, agents []string) string {
	q := t[p.ppid]
	for i := 0; q != nil && q.pid > 1 && i < 64; i++ {
		if a := agentOf(q, agents); a != "" {
			return a
		}
		q = t[q.ppid]
	}
	return ""
}

func envAgent(pid int) (agent, via string, ambiguous bool) {
	out := run("ps", "eww", "-o", "command=", "-p", strconv.Itoa(pid))
	hits := map[string][]string{}
	for _, m := range markers {
		if strings.Contains(out, " "+m.name+"="+m.prefix) {
			hits[m.agent] = append(hits[m.agent], m.name)
		}
	}
	var as []string
	for a, v := range hits {
		agent, via = a, strings.Join(v, ",")
		as = append(as, a)
	}
	sort.Strings(as)
	if len(as) > 1 {
		via = strings.Join(as, "+")
	}
	return agent, via, len(as) > 1
}

// record merges live agent-descended processes into the snapshot file (atomic write) and prunes entries >7 days old.
func record(t map[int]*proc, agents []string, path string, me, self int) (map[int]entry, int) {
	var f struct {
		Entries []entry `json:"entries"`
	}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &f); err != nil {
			fatal(fmt.Errorf("corrupt snapshot %s: %v (delete it to start over)", path, err))
		}
	}
	now := time.Now()
	snap := map[int]entry{}
	for _, e := range f.Entries {
		if now.Sub(e.Seen) < 7*24*time.Hour {
			snap[e.PID] = e
		}
	}
	n := 0
	for _, p := range t {
		if p.uid != me || p.pid == self || p.stat[0] == 'Z' {
			continue
		}
		if a := ancestry(t, p, agents); a != "" {
			snap[p.pid] = entry{p.pid, p.start, p.cmd, a, now}
			n++
		}
	}
	f.Entries = f.Entries[:0]
	for _, e := range snap {
		f.Entries = append(f.Entries, e)
	}
	sort.Slice(f.Entries, func(i, j int) bool { return f.Entries[i].PID < f.Entries[j].PID })
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fatal(err)
	}
	tmp, err := os.CreateTemp(dir, ".snapshot-*")
	if err != nil {
		fatal(err)
	}
	if err := json.NewEncoder(tmp).Encode(f); err != nil {
		fatal(err)
	}
	if err := tmp.Close(); err != nil {
		fatal(err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		fatal(err)
	}
	return snap, n
}

func protectedSet(t map[int]*proc, self int) map[int]bool {
	p := map[int]bool{0: true, 1: true, self: true}
	for pid := self; t[pid] != nil && pid > 1; pid = t[pid].ppid {
		p[pid] = true
	}
	return p
}

// targetsOf: the candidate, its descendants, and its process group (only when the group holds neither the tool
// nor its ancestors; extra group members must themselves be orphans). nil = unsafe, caller skips.
func targetsOf(t map[int]*proc, root *proc, me int, prot map[int]bool) []*proc {
	set := map[int]bool{root.pid: true}
	safe := root.pgid > 1
	for pid := range prot {
		if q := t[pid]; q != nil && q.pgid == root.pgid {
			safe = false
		}
	}
	if safe {
		for _, p := range t {
			if p.pgid == root.pgid && p.ppid == 1 {
				set[p.pid] = true
			}
		}
	}
	for grew := true; grew; {
		grew = false
		for _, p := range t {
			if !set[p.pid] && set[p.ppid] {
				set[p.pid], grew = true, true
			}
		}
	}
	var out []*proc
	for pid := range set {
		if prot[pid] {
			return nil
		}
		if p := t[pid]; p.uid == me {
			out = append(out, p)
		}
	}
	return out
}

// live: same pid AND same start time AND same command, not a zombie (guards against PID reuse).
func live(cur map[int]*proc, p *proc) bool {
	q := cur[p.pid]
	return q != nil && q.start == p.start && q.cmd == p.cmd && q.stat[0] != 'Z'
}

func signalAll(all map[int]*proc, sig syscall.Signal) {
	cur := psTable()
	for _, p := range all {
		if live(cur, p) {
			syscall.Kill(p.pid, sig)
		}
	}
}

func anyLive(all map[int]*proc) bool {
	cur := psTable()
	for _, p := range all {
		if live(cur, p) {
			return true
		}
	}
	return false
}

func main() {
	sub := len(os.Args) > 1 && os.Args[1] == "snapshot"
	if sub {
		os.Args = append(os.Args[:1], os.Args[2:]...)
	}
	home, _ := os.UserHomeDir()
	var extra names
	doKill := flag.Bool("kill", false, "SIGTERM then (after 3s) SIGKILL candidates, their descendants and process group; default is a dry run")
	cpuThr := flag.Float64("cpu", 1.0, "CPU% threshold, averaged over a 2s sample")
	snapPath := flag.String("snapshot-file", filepath.Join(home, ".local/state/agentsweep/snapshot.json"), "snapshot file")
	flag.Var(&extra, "agent", "additional agent executable name (repeatable)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: agentsweep [snapshot] [flags]\n"+
			"  Lists (and with --kill, kills) orphaned (PPID 1) processes linked to an AI agent that listen on a\n"+
			"  TCP port or use CPU. Linked via agent env markers, else the snapshot file, never by guess.\n"+
			"  snapshot: only record live agent-descended processes (run it from cron/launchd while agents run).")
		flag.PrintDefaults()
	}
	flag.Parse()
	agents := append(append([]string{}, builtin...), extra...)
	me, self := os.Getuid(), os.Getpid()

	table := psTable()
	snap, n := record(table, agents, *snapPath, me, self)
	if sub {
		fmt.Printf("snapshot: %d live agent-descended process(es) recorded; %d entries in %s\n", n, len(snap), *snapPath)
		return
	}

	c0, w0 := cpuTimes(), time.Now()
	time.Sleep(2 * time.Second)
	c1, dt := cpuTimes(), time.Since(w0).Seconds()
	table = psTable()
	ports := listeners()
	prot := protectedSet(table, self)

	pids := make([]int, 0, len(table))
	for pid := range table {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	var cands []*cand
	liveUnder := 0
	for _, pid := range pids {
		p := table[pid]
		if p.uid != me || p.stat[0] == 'Z' || prot[pid] || agentOf(p, agents) != "" {
			continue
		}
		cpu := 0.0
		if a, ok := c0[pid]; ok {
			cpu = (c1[pid] - a) / dt * 100
		}
		if len(ports[pid]) == 0 && cpu < *cpuThr {
			continue
		}
		if p.ppid != 1 { // still under a live parent: recorded in the snapshot, never a kill candidate
			if ancestry(table, p, agents) != "" {
				liveUnder++
			}
			continue
		}
		c := &cand{p: p, ports: ports[pid], cpu: cpu}
		if ag, via, amb := envAgent(pid); amb {
			c.agent, c.link, c.skip = "?", "env("+via+")", "ambiguous env markers"
		} else if ag != "" {
			c.agent, c.link = ag, "env("+via+")"
		} else if e, ok := snap[pid]; ok {
			c.agent, c.link = e.Agent, "snapshot"
			if e.Start != p.start || e.Command != p.cmd {
				c.skip = "snapshot entry start time/command mismatch (PID reused?)"
			}
		} else {
			continue // no linkage evidence: not ours
		}
		cands = append(cands, c)
	}

	if *doKill {
		all := map[int]*proc{}
		for _, c := range cands {
			if c.skip != "" {
				continue
			}
			if c.targets = targetsOf(table, c.p, me, prot); c.targets == nil {
				c.skip = "tree/group contains the tool or its ancestors"
			}
			for _, t := range c.targets {
				all[t.pid] = t
			}
		}
		signalAll(all, syscall.SIGTERM)
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end) && anyLive(all); {
			time.Sleep(100 * time.Millisecond)
		}
		signalAll(all, syscall.SIGKILL)
		time.Sleep(300 * time.Millisecond)
		cur := psTable()
		for _, c := range cands {
			for _, t := range c.targets {
				if live(cur, t) {
					c.left = append(c.left, t.pid)
				}
			}
		}
	}

	killed, skipped, survived := 0, 0, 0
	for _, c := range cands {
		var why []string
		if len(c.ports) > 0 {
			why = append(why, "port "+strings.Join(c.ports, ","))
		}
		if c.cpu >= *cpuThr {
			why = append(why, fmt.Sprintf("cpu %.1f%%", c.cpu))
		}
		action := "dry-run (use --kill)"
		switch {
		case c.skip != "":
			action, skipped = "skipped: "+c.skip, skipped+1
		case *doKill && len(c.left) > 0:
			action, survived = fmt.Sprintf("SURVIVED pids %v", c.left), survived+1
		case *doKill:
			action, killed = fmt.Sprintf("killed (%d process(es))", len(c.targets)), killed+1
		}
		cmd := c.p.cmd
		if len(cmd) > 100 {
			cmd = cmd[:100] + "..."
		}
		fmt.Printf("pid=%d agent=%s cmd=%q why=%q link=%s action=%s\n", c.p.pid, c.agent, cmd, strings.Join(why, "; "), c.link, action)
	}
	fmt.Printf("summary: %d candidate(s), %d killed, %d skipped, %d survived; %d busy/listening process(es) still under a live agent left alone\n",
		len(cands), killed, skipped, survived, liveUnder)
	if survived > 0 {
		os.Exit(1)
	}
}
