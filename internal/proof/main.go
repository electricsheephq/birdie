//go:build proof

// Command proof runs a separate birdie (a real daemon, real `birdie mcp`
// bridges and stand-in Claude Code conversations), breaks it on purpose, and
// accounts for every message: shown once, or its sender told.
//
//	go run -tags proof ./internal/proof -plant none -messages 200
//
// It never inherits its own environment: a bridge that did could find the
// real Claude Code conversation the rig was started from and push into it.
package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"birdie/internal/bus"
	"birdie/internal/store"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "stand-in" {
		standIn()
		return
	}
	run()
}

// ---- the stand-in Claude Code conversation (its own process) ----

type command struct{ Op, Tok, To, Priority, Status string }

// outcome is what the sending conversation was told about one message.
type outcome struct{ Tok, ID, Err string }

// standIn keeps a registry entry and an inbox socket like Claude Code, runs
// the bridge as its child, and writes down every frame it is given.
func standIn() {
	dir, sid := os.Getenv("RIG_DIR"), os.Getenv("RIG_SID")
	sock := filepath.Join(dir, sid+".sock")
	l, err := net.Listen("unix", sock)
	must(err)
	seen, err := os.OpenFile(filepath.Join(dir, sid+".seen"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	must(err)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				// Only a whole line is a frame; Claude Code drops a torn one.
				line, err := bufio.NewReaderSize(c, 1<<20).ReadBytes('\n')
				if err == nil {
					seen.Write(line)
				}
			}()
		}
	}()
	register := func(status string) {
		entry, _ := json.Marshal(map[string]any{"sessionId": sid, "name": sid, "nameSource": "user", "cwd": dir,
			"status": status, "statusUpdatedAt": time.Now().UnixMilli(), "messagingSocketPath": sock})
		path := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "sessions", fmt.Sprintf("%d.json", os.Getpid()))
		must(os.WriteFile(path+".new", entry, 0o600))
		must(os.Rename(path+".new", path))
	}
	register("idle")

	var out sync.Mutex
	report := func(o outcome) {
		b, _ := json.Marshal(o)
		out.Lock()
		defer out.Unlock()
		os.Stdout.Write(append(b, '\n'))
	}
	var b *bridge
	b = startBridge(report)
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		var c command
		must(json.Unmarshal(in.Bytes(), &c))
		switch c.Op {
		case "send":
			b.send(c)
		case "status":
			register(c.Status)
		case "kill-bridge":
			b.kill("bridge died")
			b = startBridge(report)
		}
	}
	b.kill(senderGone)
}

// senderGone is the outcome of a send whose own conversation died with it:
// nobody is left to tell.
const senderGone = "the sending conversation is gone"

type bridge struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	report func(outcome)
	mu     sync.Mutex
	next   int
	calls  map[int]string
	gone   chan struct{}
}

func startBridge(report func(outcome)) *bridge {
	b := &bridge{report: report, calls: map[int]string{}, gone: make(chan struct{})}
	b.cmd = exec.Command(os.Getenv("RIG_BIN"), "mcp", "--as", "claude", "--url", os.Getenv("RIG_URL"))
	b.cmd.Stderr = os.Stderr
	var err error
	b.in, err = b.cmd.StdinPipe()
	must(err)
	stdout, err := b.cmd.StdoutPipe()
	must(err)
	must(b.cmd.Start())
	ready := make(chan struct{})
	go func() {
		defer close(b.gone)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64<<10), 64<<20)
		for sc.Scan() {
			var r struct {
				ID     int
				Error  *struct{ Message string }
				Result struct {
					IsError bool
					Content []struct{ Text string }
				}
			}
			if json.Unmarshal(sc.Bytes(), &r) != nil || r.ID == 0 {
				continue
			}
			if r.ID == 1 {
				close(ready)
				continue
			}
			b.mu.Lock()
			tok := b.calls[r.ID]
			delete(b.calls, r.ID)
			b.mu.Unlock()
			o := outcome{Tok: tok}
			text := ""
			if len(r.Result.Content) > 0 {
				text = r.Result.Content[0].Text
			}
			var sent struct {
				ID string `json:"message_id"`
			}
			json.Unmarshal([]byte(text), &sent)
			switch {
			case r.Error != nil:
				o.Err = r.Error.Message
			case r.Result.IsError:
				o.Err = "refused: " + text
			default:
				o.ID = sent.ID
			}
			b.report(o)
		}
	}()
	b.write(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "claude-code"}}})
	select {
	case <-ready:
	case <-b.gone:
	}
	b.next = 1
	b.write(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return b
}

func (b *bridge) write(v any) error {
	line, _ := json.Marshal(v)
	_, err := b.in.Write(append(line, '\n'))
	return err
}

func (b *bridge) send(c command) {
	b.mu.Lock()
	b.next++
	id := b.next
	b.calls[id] = c.Tok
	b.mu.Unlock()
	b.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{
		"name": "send_message", "arguments": map[string]any{"to": c.To, "kind": "result", "priority": c.Priority, "content": "tok:" + c.Tok + ":"}}})
}

// kill ends the bridge without a goodbye. Calls it hadn't answered fail, as
// Claude Code reports them.
func (b *bridge) kill(why string) {
	b.cmd.Process.Kill()
	b.in.Close()
	<-b.gone
	b.cmd.Wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, tok := range b.calls {
		b.report(outcome{Tok: tok, Err: why})
	}
	b.calls = map[int]string{}
}

// ---- the rig ----

type world struct {
	dir, bin, db, addr string
	daemon             *exec.Cmd
	logs               *os.File
	faults             atomic.Bool
	mu                 sync.Mutex
	rng                *rand.Rand
	dropReq, dropResp  float64
	counts             map[string]int
}

func (w *world) env(extra ...string) []string {
	return append([]string{"PATH=/usr/bin:/bin", "HOME=" + w.dir, "TMPDIR=" + w.dir, "XDG_CONFIG_HOME=" + w.dir,
		"CLAUDE_CONFIG_DIR=" + filepath.Join(w.dir, "c")}, extra...)
}

func (w *world) roll(p float64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.faults.Load() && w.rng.Float64() < p
}

func (w *world) count(k string) {
	w.mu.Lock()
	w.counts[k]++
	w.mu.Unlock()
}

func freeAddr() string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	defer l.Close()
	if strings.HasSuffix(l.Addr().String(), ":7777") {
		panic("that is the live birdie's port")
	}
	return l.Addr().String()
}

func (w *world) startDaemon() {
	w.daemon = exec.Command(w.bin, "serve", "--addr", w.addr, "--db", w.db, "--loop-limit", "0", "--hold-for", "30m")
	w.daemon.Env, w.daemon.Dir = w.env(), w.dir
	w.daemon.Stdout, w.daemon.Stderr = w.logs, w.logs
	must(w.daemon.Start())
	for range 200 {
		if r, err := http.Get("http://" + w.addr + "/healthz"); err == nil {
			r.Body.Close()
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	panic("the copy of the daemon didn't start; see logs in " + w.dir)
}

func (w *world) killDaemon() { w.daemon.Process.Kill(); w.daemon.Wait() }

// skip makes an hour pass, by moving every time in the database back: leases
// run out, digests fall due, and mail for a session that is gone expires.
// The daemon must be down.
func (w *world) skip() {
	db, err := sql.Open("sqlite", "file:"+w.db+"?_pragma=busy_timeout(5000)")
	must(err)
	defer db.Close()
	for table, columns := range map[string][]string{
		"messages":       {"created_at", "next_attempt_at", "held_at", "lease_until"},
		"inbox_releases": {"released_at"},
		"sessions":       {"active_at", "last_seen", "ended_at", "hold_until"},
	} {
		for _, c := range columns {
			_, err := db.Exec(fmt.Sprintf(`UPDATE %s SET %s = %s - 3600000 WHERE %s > 3600000`, table, c, c, c))
			must(err)
		}
	}
}

// ServeHTTP stands between the bridges and the daemon and loses requests, or
// their answers after the daemon has acted.
func (w *world) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if w.roll(w.dropReq) {
		w.count("requests lost")
		panic(http.ErrAbortHandler)
	}
	req, _ := http.NewRequestWithContext(r.Context(), r.Method, "http://"+w.addr+r.URL.RequestURI(), bytes.NewReader(body))
	req.Header = r.Header.Clone()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	answer, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	if w.roll(w.dropResp) {
		w.count("answers lost")
		panic(http.ErrAbortHandler)
	}
	for k, v := range resp.Header {
		rw.Header()[k] = v
	}
	rw.WriteHeader(resp.StatusCode)
	rw.Write(answer)
}

// plants are bugs put into a build of birdie, to show the rig finds them.
var plants = map[string]struct{ file, old, new string }{
	// Confirms a push before showing it: a bridge that dies between loses it.
	"loss": {"internal/mcpserver/server.go", "\t\t\tif stop == nil {\n\t\t\t\tshown, returned, err = claude.pushClaim(",
		"\t\t\tif stop == nil {\n\t\t\t\tfor _, m := range ready {\n\t\t\t\t\tb.ack(m)\n\t\t\t\t}\n\t\t\t\ttime.Sleep(200 * time.Millisecond)\n\t\t\t\tshown, returned, err = claude.pushClaim("},
	// Forgets what it showed: a lost confirmation shows the message again.
	"repeat": {"internal/mcpserver/server.go", "\t_, ok := s.pushed[id]\n\treturn ok\n", "\t_, _ = s.pushed[id]\n\treturn false\n"},
	// Reports a send that never reached the daemon as sent.
	"silence": {"internal/client/client.go", "\treturn m, c.do(ctx, http.MethodPost, \"/v1/messages\", in, &m)\n",
		"\terr := c.do(ctx, http.MethodPost, \"/v1/messages\", in, &m)\n\tvar refused *APIError\n\tif !errors.As(err, &refused) {\n\t\terr = nil\n\t}\n\treturn m, err\n"},
}

func build(plant, dir string) string {
	bin := filepath.Join(dir, "birdie")
	args := []string{"build", "-o", bin}
	if plant != "none" {
		p, ok := plants[plant]
		if !ok {
			panic("no such plant: " + plant)
		}
		src, err := os.ReadFile(p.file)
		must(err)
		if strings.Count(string(src), p.old) != 1 {
			panic("the plant doesn't fit the code any more: " + plant)
		}
		changed := filepath.Join(dir, "planted.go")
		must(os.WriteFile(changed, []byte(strings.Replace(string(src), p.old, p.new, 1)), 0o600))
		abs, _ := filepath.Abs(p.file)
		overlay, _ := json.Marshal(map[string]any{"Replace": map[string]string{abs: changed}})
		must(os.WriteFile(filepath.Join(dir, "overlay.json"), overlay, 0o600))
		args = append(args, "-overlay", filepath.Join(dir, "overlay.json"))
	}
	c := exec.Command("go", append(args, "./cmd/birdie")...)
	c.Stdout, c.Stderr = os.Stderr, os.Stderr
	must(c.Run())
	return bin
}

var token = regexp.MustCompile(`tok:([0-9a-z-]+):`)

func run() {
	plant := flag.String("plant", "none", "none, loss, repeat or silence")
	n := flag.Int("messages", 200, "messages to send")
	every := flag.Int("crash-every", 25, "messages between crashes; 0 for none")
	seed := flag.Int64("seed", 1, "seed for the faults")
	lose := flag.Float64("lose", 0.03, "share of requests lost, and of answers lost")
	pace := flag.Duration("pace", 40*time.Millisecond, "time between sends")
	crash := flag.String("crash", "both", "what crashes: daemon, bridge or both")
	keep := flag.Bool("keep", false, "keep the run's folder")
	flag.Parse()

	// Short, because a Unix socket's path has to fit in about 100 bytes.
	dir, err := os.MkdirTemp("", "bp")
	must(err)
	if !*keep {
		defer os.RemoveAll(dir)
	}
	must(os.MkdirAll(filepath.Join(dir, "c", "sessions"), 0o700))
	w := &world{dir: dir, bin: build(*plant, dir), db: filepath.Join(dir, "bus.db"), addr: freeAddr(),
		rng: rand.New(rand.NewSource(*seed)), dropReq: *lose, dropResp: *lose, counts: map[string]int{}}
	w.logs, err = os.Create(filepath.Join(dir, "log"))
	must(err)
	st, err := store.Open(w.db)
	must(err)
	const tok = "made-up-token"
	must(st.CreateAgent(context.Background(), bus.Agent{Name: "claude", TokenHash: bus.HashToken(tok), Delivery: bus.DeliveryPull, CreatedAt: time.Now()}))
	st.Close()
	w.startDaemon()
	defer w.killDaemon()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)
	go (&http.Server{Handler: w, ErrorLog: slog.NewLogLogger(slog.NewTextHandler(io.Discard, nil), 0)}).Serve(l)

	told := map[string]outcome{}
	var toldMu sync.Mutex
	self, _ := os.Executable()
	// The last one dies for good halfway through.
	sids := []string{"s0", "s1", "s2", "s3"}
	var ins []io.WriteCloser
	for _, sid := range sids {
		c := exec.Command(self, "stand-in")
		c.Dir, c.Stderr = dir, w.logs
		c.Env = w.env("RIG_DIR="+dir, "RIG_SID="+sid, "RIG_BIN="+w.bin, "RIG_URL=http://"+l.Addr().String(), "BIRDIE_TOKEN="+tok)
		in, err := c.StdinPipe()
		must(err)
		out, err := c.StdoutPipe()
		must(err)
		must(c.Start())
		ins = append(ins, in)
		defer func() { in.Close(); c.Wait() }()
		go func() {
			sc := bufio.NewScanner(out)
			sc.Buffer(nil, 8<<20)
			for sc.Scan() {
				var o outcome
				if json.Unmarshal(sc.Bytes(), &o) == nil {
					toldMu.Lock()
					told[o.Tok] = o
					toldMu.Unlock()
				}
			}
		}()
	}
	order := func(i int, c command) { b, _ := json.Marshal(c); ins[i].Write(append(b, '\n')) }
	time.Sleep(2 * time.Second) // the sessions report themselves

	w.faults.Store(true)
	pick := rand.New(rand.NewSource(*seed + 1))
	from, to := map[string]string{}, map[string]string{}
	senders := len(sids)
	for i := range *n {
		if i == *n/2 {
			senders--
			ins[senders].Close()
			w.count("conversations gone for good")
		}
		if i%10 == 9 {
			order(pick.Intn(senders), command{Op: "status", Status: []string{"idle", "busy"}[pick.Intn(2)]})
		}
		a := pick.Intn(senders)
		b := (a + 1 + pick.Intn(len(sids)-1)) % len(sids)
		t := fmt.Sprintf("%d-%d", *seed, i)
		from[t], to[t] = sids[a], sids[b]
		order(a, command{Op: "send", Tok: t, To: "claude/" + sids[b], Priority: []string{"p0", "p1", "p1", "p3"}[pick.Intn(4)]})
		time.Sleep(*pace)
		if *every > 0 && i%*every == *every-1 {
			if *crash == "daemon" || *crash == "both" && pick.Intn(2) == 0 {
				w.count("daemon crashes")
				w.killDaemon()
				w.startDaemon()
			} else {
				w.count("bridge crashes")
				order(pick.Intn(senders), command{Op: "kill-bridge"})
			}
		}
	}
	// Calm: no more faults, everyone idle, time passes, and what is left
	// arrives or expires.
	w.faults.Store(false)
	for i := range senders {
		order(i, command{Op: "status", Status: "idle"})
	}
	time.Sleep(5 * time.Second)
	db, err := sql.Open("sqlite", "file:"+w.db+"?mode=ro&_pragma=busy_timeout(5000)")
	must(err)
	defer db.Close()
	open := func() (k int) {
		must(db.QueryRow(`SELECT COUNT(*) FROM messages WHERE status IN ('queued','claimed')`).Scan(&k))
		return k
	}
	// Hours pass until the last digest is out. Once the live conversations have
	// theirs, only mail for the one that is gone is left, and that expires when
	// the daemon has listened for 90 s after a start.
	theirs := func() (k int) {
		must(db.QueryRow(`SELECT COUNT(*) FROM messages WHERE status IN ('queued','claimed') AND to_session != ?`, sids[senders]).Scan(&k))
		return k
	}
	for try, since := 0, 1000; open() > 0 && try < 900; try, since = try+1, since+1 {
		if since >= 170 || since >= 20 && theirs() > 0 {
			since = 0
			w.killDaemon()
			w.skip()
			w.startDaemon()
		}
		time.Sleep(time.Second)
	}
	time.Sleep(2 * time.Second)
	w.judge(*plant, *seed, *n, sids, from, to, told, &toldMu, open())
}

// decode is what the frames in b put on the conversation's screen.
func decode(b []byte) string {
	var out strings.Builder
	for line := range bytes.Lines(b) {
		var f struct{ Message struct{ Content string } }
		must(json.Unmarshal(line, &f))
		out.WriteString(f.Message.Content + "\n")
	}
	return out.String()
}

// toldLater reports whether a notice on the sender's screen says message id
// won't arrive. A notice that it is held doesn't: it promises more news.
func toldLater(screen, id string) bool {
	for _, frame := range strings.Split(screen, "<birdie-message ") {
		if strings.Contains(frame, `from="birdie"`) && strings.Contains(frame, "essage "+id) &&
			(strings.Contains(frame, " expired. ") || strings.Contains(frame, "could not be delivered")) {
			return true
		}
	}
	return false
}

func (w *world) judge(plant string, seed int64, n int, sids []string, from, to map[string]string, told map[string]outcome, mu *sync.Mutex, open int) {
	// Mail that is still on its way when the rig stops waiting isn't lost.
	db, err := sql.Open("sqlite", "file:"+w.db+"?mode=ro&_pragma=busy_timeout(5000)")
	must(err)
	defer db.Close()
	waiting := map[string]bool{}
	rows, err := db.Query(`SELECT content FROM messages WHERE status IN ('queued','claimed')`)
	must(err)
	for rows.Next() {
		var c string
		must(rows.Scan(&c))
		if m := token.FindStringSubmatch(c); m != nil {
			waiting[m[1]] = true
		}
	}
	must(rows.Err())
	shown, wrong, screen := map[string]int{}, 0, map[string]string{}
	for _, sid := range sids {
		b, err := os.ReadFile(filepath.Join(w.dir, sid+".seen"))
		must(err)
		screen[sid] = decode(b)
		for _, m := range token.FindAllStringSubmatch(screen[sid], -1) {
			shown[m[1]]++
			if to[m[1]] != sid {
				wrong++
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	res := map[string][]string{}
	add := func(k, t string) { res[k] = append(res[k], t) }
	for t := range from {
		o, answered := told[t]
		switch k := shown[t]; {
		case o.Err == senderGone && k <= 1:
			add("sender gone too", t)
		case !answered:
			add("no answer", t)
		case k > 1:
			add("REPEATED", t)
		case k == 1 && o.Err != "":
			add("ARRIVED BUT SENDER TOLD IT FAILED", t)
		case k == 1:
			add("arrived once", t)
		case o.Err != "":
			add("not sent, sender told", t)
		case o.ID != "" && toldLater(screen[from[t]], o.ID):
			add("not delivered, sender told later", t)
		case waiting[t]:
			add("still on its way", t)
		default:
			add("LOST IN SILENCE", t)
		}
	}
	sum := map[string]any{"plant": plant, "seed": seed, "messages": n, "faults": w.counts, "still open": open, "in the wrong conversation": wrong}
	for k, v := range res {
		sum[k] = len(v)
		if k == strings.ToUpper(k) && len(v) > 0 {
			sum[k+" (examples)"] = v[:min(5, len(v))]
		}
	}
	b, _ := json.MarshalIndent(sum, "", "  ")
	fmt.Println(string(b))
	if total := len(from); total != n {
		panic("the rig lost count")
	}
}
