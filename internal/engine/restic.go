// SPDX-License-Identifier: GPL-3.0-or-later
// Copyright (C) 2026 techgaud

package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// termGrace is how long a restic child gets to clean up after SIGTERM before
// it is killed. restic handles SIGTERM by cancelling its work and removing its
// lock, and a repository on a remote backend can need a while to do so.
var termGrace = 30 * time.Second

// retryLockWait is how long a command that found the repository locked waits
// for the lock on its second attempt (restic's --retry-lock).
var retryLockWait = 2 * time.Minute

// Restic drives the restic CLI. It is the first and default engine.
//
// Every method shells out to the restic binary with --json where restic
// supports it, and parses the result. The repository password is never
// placed on the child process's argv and never logged: it is written to a
// 0600 temporary file for the lifetime of a single restic invocation and
// handed to the child as RESTIC_PASSWORD_FILE, then removed.
type Restic struct {
	// binary is the path to the restic executable.
	binary string

	// Logger receives the driver's own warnings. NewRestic sets it to
	// slog.Default().
	Logger *slog.Logger

	// version is the parsed result of `restic version`, kept once a call has
	// got one. It is provenance for the records, not a hot path, so it is asked
	// for when the first record needs it.
	versionMu sync.Mutex
	version   string
}

// NewRestic returns a restic driver using the given binary path (default
// "restic" if empty).
func NewRestic(binary string) *Restic {
	if binary == "" {
		binary = "restic"
	}
	return &Restic{binary: binary, Logger: slog.Default()}
}

// compile-time assertion that the driver satisfies the interface.
var _ Engine = (*Restic)(nil)

func (r *Restic) Name() string { return "restic" }

// Version returns the restic binary's version string (e.g. "0.19.1"), for the
// run record's engine.version provenance. It shells out to `restic version`
// once and caches the parsed result. A version it cannot determine is
// reported as "unknown" rather than an error, so a run record is always
// producible: the field is provenance, never load bearing. It asks again the
// next time then.
func (r *Restic) Version(ctx context.Context) string {
	r.versionMu.Lock()
	defer r.versionMu.Unlock()
	if r.version != "" {
		return r.version
	}
	cmd := exec.CommandContext(ctx, r.binary, "version")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	// `restic version` prints e.g. "restic 0.19.1 compiled with go1.24 on
	// linux/amd64". Take the second whitespace field.
	fields := strings.Fields(string(out))
	if len(fields) < 2 || fields[0] != "restic" {
		return "unknown"
	}
	r.version = fields[1]
	return r.version
}

func (r *Restic) EnsureRepo(ctx context.Context, repo Repo) error {
	_, err := r.run(ctx, repo, nil, "cat", "config")
	if err == nil {
		return nil
	}

	// Only exit 10 means there is no repository. Anything else (an access
	// error, a wrong password, a lock, a network failure) is returned with
	// restic's own text and never reaches the guard or init.
	if !errors.Is(err, ErrNoRepository) {
		return fmt.Errorf("engine: check repository: %w", err)
	}

	// The repository is uninitialized or empty. Auto-initializing is correct
	// for a genuinely new service's first backup, but for a service that has
	// backed up before it would silently paper over a destination whose
	// backups are gone (the repo dir wiped, or the config now pointing at a
	// fresh empty location), destroying the signal that the prior backups
	// vanished. Give the caller the final say on whether this init is allowed:
	// a non-nil GuardInit that returns an error refuses it, surfaced as this
	// method's failure. A nil guard, or a nil return, initializes as before.
	if repo.GuardInit != nil {
		if gerr := repo.GuardInit(); gerr != nil {
			var rerr *resticError
			if errors.As(err, &rerr) && rerr.stderr != "" {
				return fmt.Errorf("%w (restic said: %s)", gerr, rerr.stderr)
			}
			return gerr
		}
	}

	if _, err := r.run(ctx, repo, nil, "init"); err != nil {
		return fmt.Errorf("engine: init repository: %w", err)
	}
	return nil
}

func (r *Restic) Backup(ctx context.Context, req BackupRequest) (BackupResult, error) {
	if (len(req.Paths) == 0) == (req.Stdin == nil) {
		return BackupResult{}, errors.New("engine: backup request must set exactly one of Paths or Stdin")
	}

	args := []string{"backup", "--json"}
	if req.Host != "" {
		args = append(args, "--host", req.Host)
	}
	for _, tag := range req.Tags {
		args = append(args, "--tag", tag)
	}
	for _, pattern := range req.Excludes {
		args = append(args, "--exclude", pattern)
	}
	if req.ExcludeCaches {
		args = append(args, "--exclude-caches")
	}

	var stdin io.Reader
	if req.Stdin != nil {
		// A stdin backup cannot be run twice, because its dump is already
		// partly read, so it waits for a lock on its one attempt.
		args = withRetryLock(args)
		args = append(args, "--stdin")
		if req.StdinFilename != "" {
			args = append(args, "--stdin-filename", req.StdinFilename)
		}
		stdin = req.Stdin
	} else {
		args = append(args, req.Paths...)
	}

	var summary summaryScan
	out := &lineWriter{max: maxLine, each: summary.line}
	_, runErr := r.runTo(ctx, req.Repo, stdin, out, args...)
	out.end()

	// Use the summary message even when runErr is set: for a
	// --stdin backup, restic reads its stdin through an OS pipe, which has
	// no way to signal "the writer errored" to the reading end, only a
	// plain close indistinguishable from a clean end of input (see
	// runStreamBackup's doc comment in the orchestrator package for the
	// full mechanics). So restic itself can complete and exit 0, printing a
	// real "summary" message with a real snapshot ID, while run still
	// surfaces a non-nil error here because the copy into its stdin
	// failed. Returning that summary's SnapshotID alongside the
	// error (instead of discarding it as BackupResult{}) is what lets a
	// caller find and delete the snapshot restic wrote despite the failure,
	// rather than losing track of it.
	result, found := summary.result, summary.found
	if !found {
		// No summary in stdout: nothing was written, or runErr already
		// explains why there's no output to read. Report whichever error
		// is more informative, preferring runErr since a missing summary with
		// no runErr (a summary-shaped restic invocation produced no summary
		// line) still needs to surface as a backup failure.
		if runErr != nil {
			return BackupResult{}, fmt.Errorf("engine: backup: %w", runErr)
		}
		return BackupResult{}, fmt.Errorf("engine: backup: %w", errNoSummary)
	}
	if runErr != nil {
		return result, fmt.Errorf("engine: backup: %w", runErr)
	}
	return result, nil
}

// resticBackupMessage is the shape of one line of `restic backup --json`
// output that matters to Ballast: the final "summary" message. restic also
// emits "status", "verbose_status", and "error" messages on the way there,
// which are read and dropped as they come.
type resticBackupMessage struct {
	MessageType         string  `json:"message_type"`
	SnapshotID          string  `json:"snapshot_id"`
	DataAdded           uint64  `json:"data_added"`
	FilesNew            uint64  `json:"files_new"`
	TotalDuration       float64 `json:"total_duration"`
	TotalBytesProcessed uint64  `json:"total_bytes_processed"`
	TotalFilesProcessed uint64  `json:"total_files_processed"`
}

var errNoSummary = errors.New("no summary message in restic backup output")

// summaryScan takes the first "summary" message out of the lines of restic backup
// --json, wherever it is and whatever restic prints after it.
type summaryScan struct {
	found  bool
	result BackupResult
}

func (s *summaryScan) line(text []byte) {
	// restic writes the word as it is, so a line without it is no summary, and most
	// lines of a long backup are not, which makes them not worth a decode.
	if s.found || !bytes.Contains(text, []byte(`"summary"`)) {
		return
	}
	var msg resticBackupMessage
	if err := json.Unmarshal(text, &msg); err != nil {
		// Not every line is guaranteed to unmarshal into this shape;
		// skip anything that doesn't rather than fail the whole backup
		// on an informational line we don't care about.
		return
	}
	if msg.MessageType != "summary" {
		return
	}
	s.found = true
	s.result = BackupResult{
		SnapshotID:     msg.SnapshotID,
		BytesAdded:     msg.DataAdded,
		FilesNew:       msg.FilesNew,
		Duration:       time.Duration(msg.TotalDuration * float64(time.Second)),
		BytesProcessed: msg.TotalBytesProcessed,
		FilesProcessed: msg.TotalFilesProcessed,
	}
}

// PlanForget asks restic what the policy would delete. It takes no lock, so it
// does not wait for a backup that is running, and it changes nothing.
func (r *Restic) PlanForget(ctx context.Context, repo Repo, policy RetentionPolicy) (ForgetPlan, error) {
	args := []string{"forget", "--dry-run", "--no-lock", "--json"}

	if policy.Last > 0 {
		args = append(args, "--keep-last", strconv.Itoa(policy.Last))
	}
	if policy.Hourly > 0 {
		args = append(args, "--keep-hourly", strconv.Itoa(policy.Hourly))
	}
	if policy.Daily > 0 {
		args = append(args, "--keep-daily", strconv.Itoa(policy.Daily))
	}
	if policy.Weekly > 0 {
		args = append(args, "--keep-weekly", strconv.Itoa(policy.Weekly))
	}
	if policy.Monthly > 0 {
		args = append(args, "--keep-monthly", strconv.Itoa(policy.Monthly))
	}
	if policy.Yearly > 0 {
		args = append(args, "--keep-yearly", strconv.Itoa(policy.Yearly))
	}
	if policy.Within != "" {
		args = append(args, "--keep-within", policy.Within)
	}
	for _, tag := range policy.KeepTags {
		args = append(args, "--keep-tag", tag)
	}

	res, err := r.run(ctx, repo, nil, args...)
	if err != nil {
		return ForgetPlan{}, fmt.Errorf("engine: forget: %w", err)
	}
	// One entry for each series of snapshots. restic prints nothing at all for a
	// repository without snapshots, which is an error here too: the caller has
	// just saved one.
	var series []struct {
		Keep   []resticSnapshot `json:"keep"`
		Remove []resticSnapshot `json:"remove"`
	}
	if err := json.Unmarshal(res.Stdout, &series); err != nil {
		return ForgetPlan{}, fmt.Errorf("engine: forget: parse output: %w", err)
	}
	var plan ForgetPlan
	for _, s := range series {
		plan.Keep = append(plan.Keep, toSnapshots(s.Keep)...)
		plan.Remove = append(plan.Remove, toSnapshots(s.Remove)...)
	}
	return plan, nil
}

// DeleteSnapshots removes the snapshots with these IDs via `restic forget
// <id>...`. No --prune here: Prune is a separate, explicit step Ballast calls on
// its own schedule.
//
// They go in groups of deleteAtOnce, and the first group that fails ends it.
func (r *Restic) DeleteSnapshots(ctx context.Context, repo Repo, ids ...string) error {
	if len(ids) == 0 || slices.Contains(ids, "") {
		return errors.New("engine: delete snapshots: empty snapshot ID")
	}
	for group := range slices.Chunk(ids, deleteAtOnce) {
		if err := r.deleteGroup(ctx, repo, group); err != nil {
			return err
		}
	}
	return nil
}

// deleteAtOnce is how many IDs go on one command line. Linux ends one at 2 MiB,
// which is about 30,000 of them.
const deleteAtOnce = 1000

// deleteGroup deletes snapshots with one command. restic deletes none of them
// when one is already gone, as after a forget of another host. So when it fails,
// the ones that are gone are left out and the rest is tried again.
func (r *Restic) deleteGroup(ctx context.Context, repo Repo, ids []string) error {
	for {
		_, err := r.run(ctx, repo, nil, append([]string{"forget"}, ids...)...)
		if err == nil {
			return nil
		}
		if rerr := (*resticError)(nil); len(ids) > 1 && errors.As(err, &rerr) {
			// The error goes into a notification, where a long list of IDs would
			// push the reason out.
			rerr.command = fmt.Sprintf("forget (%d snapshots)", len(ids))
		}
		err = fmt.Errorf("engine: delete snapshots: %w", err)
		if errors.Is(err, ErrLocked) {
			return err
		}

		there, lerr := r.Snapshots(ctx, repo)
		if lerr != nil {
			return err
		}
		var left []string
		for _, id := range ids {
			if slices.ContainsFunc(there, func(s Snapshot) bool { return strings.HasPrefix(s.ID, id) }) {
				left = append(left, id)
			}
		}
		if len(left) == len(ids) {
			return err
		}
		if len(left) == 0 {
			return nil
		}
		ids = left
	}
}

func (r *Restic) Prune(ctx context.Context, repo Repo) error {
	if _, err := r.run(ctx, repo, nil, "prune"); err != nil {
		return fmt.Errorf("engine: prune: %w", err)
	}
	return nil
}

func (r *Restic) Check(ctx context.Context, repo Repo, readData bool) error {
	args := []string{"check"}
	if readData {
		args = append(args, "--read-data")
	}

	res, err := r.run(ctx, repo, nil, args...)
	if err == nil {
		return nil
	}
	if rerr := (*resticError)(nil); errors.As(err, &rerr) {
		rerr.state = checkState(rerr.exitCode, res.Stderr)
	}
	return fmt.Errorf("engine: check: %w", err)
}

// What restic check prints on stderr. A pattern is matched against one line at a time,
// so ^ is where the line begins.
var (
	// checkVerdict is its verdict, which it gives only when nothing cut the check
	// off.
	checkVerdict = regexp.MustCompile(`^Fatal: repository contains errors`)
	// checkFinding is one damaged pack, tree or snapshot, or a damaged key or config
	// file. restic cannot open a repository with one of the last two, so it says so
	// in place of a verdict.
	checkFinding = regexp.MustCompile(`^(?:pack [0-9a-f]{64}(?:: | contains | has )|error for tree |snapshot error ` +
		`|Fatal: LoadRaw\(<key/[0-9a-f]+>\): invalid data returned|Fatal: config or key [0-9a-f]+ is damaged|Fatal: config cannot be loaded: invalid data in config file|config file has zero size)`)
	// checkNoLock is a lock that could not be made, for another reason than a lock
	// someone else holds. One is a damaged lock file, which says nothing about the
	// backups.
	checkNoLock = regexp.MustCompile(`^(?:Fatal: invalid lock file: |unable to create lock in backend: )`)
	// checkLockLost is a lock that restic could not refresh for more than 20 minutes,
	// after which it cancels its own work.
	checkLockLost = regexp.MustCompile(`^(?:Fatal: failed to refresh lock in time|failed to refresh stale lock: )`)
	// checkFatal is any other end. Up to the verdict, restic says Fatal only about a
	// repository it could not open.
	checkFatal = regexp.MustCompile(`^Fatal: `)
)

// checkStarts is how each pattern above begins, so a line that begins with none of
// them matches none of them. signalWords is in every line that signalReceived
// matches.
var (
	checkStarts = [][]byte{[]byte("Fatal: "), []byte("pack "), []byte("error for tree "), []byte("snapshot error "),
		[]byte("config file has zero size"), []byte("unable to create lock in backend: "), []byte("failed to refresh stale lock: ")}
	signalWords = []byte("received, cleaning up")
)

// checkState says what a failed restic check found out about the repository, from
// its exit code and what stderrScan saw in all of its stderr. nil means that the
// exit code, or a signal, tells.
//
// The exit code alone does not. restic exits 1 for damage and for a backend it
// cannot reach, and a check that is cut off after it named a damaged pack exits
// 130. What it names once it has been told to stop does not count: the listing of
// the packs is cut off too then, and restic calls the ones it did not get to
// missing.
func checkState(exitCode int, seen *stderrScan) error {
	switch {
	case seen.verdict, seen.finding:
		return ErrCheckErrors
	case seen.signal:
		return nil
	case seen.lockLost:
		return errLockLost
	}
	switch exitCode {
	case exitNoExit, exitOK, exitCrashed, exitNoRepository, exitLocked, exitWrongPassword, exitInterrupted:
		return nil
	case exitFailure:
		if seen.noLock {
			return errNotLocked
		}
		if seen.fatal {
			return ErrNotOpened
		}
	}
	return errNoVerdict
}

// resticSnapshot is the shape of one entry in `restic snapshots --json`
// output, and in the keep and remove lists of `restic forget --json`.
type resticSnapshot struct {
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Tags     []string  `json:"tags"`
	Paths    []string  `json:"paths"`
	Summary  struct {
		TotalBytesProcessed uint64 `json:"total_bytes_processed"`
	} `json:"summary"`
}

func (r *Restic) Snapshots(ctx context.Context, repo Repo) ([]Snapshot, error) {
	res, err := r.run(ctx, repo, nil, "snapshots", "--json")
	if err != nil {
		return nil, fmt.Errorf("engine: snapshots: %w", err)
	}

	var raw []resticSnapshot
	if err := json.Unmarshal(res.Stdout, &raw); err != nil {
		return nil, fmt.Errorf("engine: snapshots: parse output: %w", err)
	}

	return toSnapshots(raw), nil
}

func toSnapshots(raw []resticSnapshot) []Snapshot {
	snapshots := make([]Snapshot, 0, len(raw))
	for _, s := range raw {
		// restic's JSON only carries "hostname"; Snapshot exposes both Host
		// and Hostname, so both are populated from it.
		snapshots = append(snapshots, Snapshot{
			ID:       s.ID,
			Time:     s.Time,
			Host:     s.Hostname,
			Hostname: s.Hostname,
			Tags:     s.Tags,
			Paths:    s.Paths,
			Bytes:    s.Summary.TotalBytesProcessed,
		})
	}
	return snapshots
}

// resticLsLine is one line of `restic ls --json` output: the snapshot header
// first, then one object per node.
type resticLsLine struct {
	StructType string `json:"struct_type"`
	Name       string `json:"name"`
	Type       string `json:"type"`
	Path       string `json:"path"`
}

// List passes on the nodes `restic ls --json` prints for dir in snapshotID, which
// reads tree metadata only. That includes dir itself, so the caller keeps the
// direct children. It takes no lock and waits for none, because ballast lists a
// snapshot while a container is stopped. What it reads is safe without one: a
// prune removes nothing that a snapshot in the repository needs.
func (r *Restic) List(ctx context.Context, repo Repo, snapshotID, dir string, each func(Node)) error {
	if snapshotID == "" {
		snapshotID = "latest"
	}
	args := []string{"ls", "--no-lock", "--json", snapshotID}
	if dir != "" {
		args = append(args, dir)
	}

	var parseErr error
	out := &lineWriter{each: func(text []byte) {
		var line resticLsLine
		if err := json.Unmarshal(text, &line); err != nil {
			parseErr = cmp.Or(parseErr, err)
		} else if line.StructType == "node" {
			each(Node{Name: line.Name, Type: line.Type, Path: line.Path})
		}
	}}
	if _, err := r.runTo(ctx, repo, nil, out, args...); err != nil {
		return fmt.Errorf("engine: ls: %w", err)
	}
	out.end()
	if parseErr != nil {
		return fmt.Errorf("engine: ls: parse output: %w", parseErr)
	}
	return nil
}

// lineWriter calls each with every line written to it that is not blank, so
// output of any length can be read as it comes. Of a line longer than max it keeps
// the first max bytes and drops the rest.
type lineWriter struct {
	each func([]byte)
	max  int    // the longest line that is kept, 0 for any length
	raw  bool   // each gets the line as it is, and not without the space around it
	rest []byte // the start of a line that has not ended yet
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.add(p)
			return n, nil
		}
		w.add(p[:i])
		w.end()
		p = p[i+1:]
	}
}

func (w *lineWriter) add(p []byte) {
	if w.max > 0 {
		p = p[:max(0, min(len(p), w.max-len(w.rest)))]
	}
	w.rest = append(w.rest, p...)
}

// end closes the line that is open.
func (w *lineWriter) end() {
	if line := bytes.TrimSpace(w.rest); len(line) > 0 {
		if w.raw {
			line = w.rest
		}
		w.each(line)
	}
	w.rest = w.rest[:0]
}

func (r *Restic) Restore(ctx context.Context, req RestoreRequest) error {
	snapshotID := req.SnapshotID
	if snapshotID == "" {
		snapshotID = "latest"
	}

	args := []string{"restore", snapshotID, "--target", req.Target}
	for _, pattern := range req.Include {
		args = append(args, "--include", pattern)
	}

	if _, err := r.run(ctx, req.Repo, nil, args...); err != nil {
		return fmt.Errorf("engine: restore: %w", err)
	}
	return nil
}

// maxStderrInError caps how much of a failed command's stderr is folded into
// the returned error, so a runaway restic invocation can't produce an
// unbounded error message.
const maxStderrInError = 4096

const (
	// maxLine is the longest line of restic's output that is read, and
	// maxStderrKept is how much of the start of stderr is kept for the message.
	// Anything past them is dropped as it comes, so restic can say as much as it
	// likes and ballast's memory stays the same.
	maxLine       = 64 << 10
	maxStderrKept = 64 << 10
)

// runResult is the captured output of one restic invocation.
type runResult struct {
	Stdout []byte
	Stderr *stderrScan
}

// stderrScan reads the stderr of one restic command as it comes. It keeps the
// first maxStderrKept bytes for the message, and for each thing that decides what
// a failed check found out, whether any line said it. The stderr is not kept.
type stderrScan struct {
	lines lineWriter
	head  []byte
	cut   bool // more came than head holds

	signal   bool // a signalReceived line
	lockLost bool // a checkLockLost line
	verdict  bool // a checkVerdict line
	finding  bool // a checkFinding line before the first signal or lost lock
	noLock   bool // a checkNoLock line
	fatal    bool // a checkFatal line

	stopped bool // a signal or a lost lock came in an earlier line
}

func newStderrScan() *stderrScan {
	s := &stderrScan{}
	s.lines = lineWriter{each: s.line, max: maxLine, raw: true}
	return s
}

func (s *stderrScan) Write(p []byte) (int, error) {
	room := maxStderrKept - len(s.head)
	s.head = append(s.head, p[:max(0, min(len(p), room))]...)
	s.cut = s.cut || len(p) > room
	return s.lines.Write(p)
}

// end says that the stderr is complete, so its last line counts without a newline.
func (s *stderrScan) end() { s.lines.end() }

// line takes one line. A finding counts only if it is in front of the first line that
// has a signal or a lost lock in it, and in that line only in front of the words.
//
// Nearly every line of a long stderr is a retry that none of the patterns is after,
// and a regexp over each of them costs more than reading them does, in time and in
// garbage. So a pattern is tried only on a line that can match it.
func (s *stderrScan) line(line []byte) {
	stop := len(line)
	if bytes.Contains(line, signalWords) {
		if at := signalReceived.FindIndex(line); at != nil {
			s.signal, stop = true, at[0]
		}
	}
	if hasAnyPrefix(line, checkStarts) {
		if at := checkLockLost.FindIndex(line); at != nil {
			s.lockLost, stop = true, min(stop, at[0])
		}
		if !s.stopped {
			s.finding = s.finding || checkFinding.Match(line[:stop])
		}
		s.verdict = s.verdict || checkVerdict.Match(line)
		s.noLock = s.noLock || checkNoLock.Match(line)
		s.fatal = s.fatal || checkFatal.Match(line)
	}
	s.stopped = s.signal || s.lockLost
}

func hasAnyPrefix(line []byte, prefixes [][]byte) bool {
	for _, p := range prefixes {
		if bytes.HasPrefix(line, p) {
			return true
		}
	}
	return false
}

// message is what of the stderr goes into an error, without the user and password
// of a URL. They are hidden before the text is cut to maxStderrInError, so the cut
// does not leave half of them.
func (s *stderrScan) message() string {
	head := s.head
	if s.cut {
		// What came after the end of head could hold the end of a URL's
		// password, and its "@" with it. Where head ends in a URL, nothing of it
		// after "://" is kept.
		word := head[bytes.LastIndexAny(head, " \t\r\n\f\"<>")+1:]
		if at := bytes.Index(word, []byte("://")); at >= 0 {
			head = append(slices.Clip(head[:len(head)-len(word)+at+3]), "***@"...)
		}
	}
	return truncateOutput(HideURLCredentials(string(head)), maxStderrInError)
}

// resticError describes a restic invocation that exited non-zero. Its
// message includes the restic subcommand, its exit code, and the head of
// stderr, truncated to a cap; it never includes the repository password, which restic
// only ever receives via a 0600 temp file, not argv and not a log line.
//
// It matches the engine's sentinel errors by restic's documented exit codes
// (10 no repository, 11 locked, 12 wrong password), and, when the context
// ended while the command ran, it also unwraps to the context's error, so a
// command stopped by a cancel or a timeout reports that and not "signal".
type resticError struct {
	command   string
	exitCode  int
	signalled bool // see signalReceived
	stderr    string
	cause     error
	ctxErr    error
	state     error // set by Check, see checkState
}

// signalReceived is what restic prints on stderr when it gets a signal, before it
// acts on it. What it says and which code it exits with after that depends on
// what it was doing. It is matched against one line at a time.
var signalReceived = regexp.MustCompile(`signal [a-z ]+ received, cleaning up`)

// restic's documented exit codes. exitFailure is any failure without a code of its
// own. exitNoExit is not one of them: the child was ended by a signal, or never ran.
// An error with exitOK is that restic's output did not end with it, see Cause.
const (
	exitNoExit        = -1
	exitOK            = 0
	exitFailure       = 1
	exitCrashed       = 2
	exitNoRepository  = 10
	exitLocked        = 11
	exitWrongPassword = 12
	exitInterrupted   = 130
)

func (e *resticError) Error() string {
	if e.stderr == "" {
		return fmt.Sprintf("restic %s: exit %d: %v", e.command, e.exitCode, e.cause)
	}
	return fmt.Sprintf("restic %s: exit %d: %s", e.command, e.exitCode, e.stderr)
}

func (e *resticError) Unwrap() []error {
	if e.ctxErr != nil {
		return []error{e.cause, e.ctxErr}
	}
	return []error{e.cause}
}

// Is reports whether target is the sentinel for this error. A restic that was
// interrupted reports a cancel, also when the signal did not come from ballast,
// as with Ctrl-C in a terminal, which every process there gets.
func (e *resticError) Is(target error) bool {
	switch target {
	case ErrCheckErrors, ErrNotOpened, errNotLocked, errLockLost, errNoVerdict:
		return e.state == target
	case context.Canceled:
		return e.ctxErr == nil && e.state != errLockLost && (e.signalled || e.exitCode == exitInterrupted)
	}
	switch e.exitCode {
	case exitNoRepository:
		return target == ErrNoRepository
	case exitLocked:
		return target == ErrLocked
	case exitWrongPassword:
		return target == ErrWrongPassword
	}
	return false
}

// Cause says in plain words why the engine could not work on a repository, or ""
// when err does not tell. It is for the reason of a record, in front of the
// engine's own message.
func Cause(err error) string {
	switch {
	case errors.Is(err, ErrLocked):
		return "the repository is locked by another process, and stayed locked for " + retryLockArg(retryLockWait)
	case errors.Is(err, ErrNoRepository):
		return "there is no repository at this location"
	case errors.Is(err, ErrWrongPassword):
		return "the repository refused the password"
	case errors.Is(err, ErrNotOpened):
		return "restic could not open the repository"
	case errors.Is(err, errNotLocked):
		return "restic could not lock the repository"
	case errors.Is(err, errLockLost):
		return "restic could not keep its lock on the repository, and stopped"
	case errors.Is(err, errNoVerdict):
		return "restic ended without a verdict on the repository"
	case errors.Is(err, exec.ErrWaitDelay):
		return "restic ended without an error, but something it had started kept its output open for " + termGrace.String() + " more"
	}
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		switch exit.ExitCode() {
		case exitNoExit:
			return "restic was killed before it finished"
		case exitCrashed:
			return "restic crashed before it finished"
		}
	}
	return ""
}

// retryLockArg formats d the way restic reads a duration, with whole minutes
// as "2m" and not Go's "2m0s".
func retryLockArg(d time.Duration) string {
	if d > 0 && d%time.Minute == 0 {
		return strconv.Itoa(int(d/time.Minute)) + "m"
	}
	return d.String()
}

// withRetryLock returns args with restic's --retry-lock set right after the
// subcommand, so the command waits for a lock held by another process.
func withRetryLock(args []string) []string {
	out := make([]string, 0, len(args)+2)
	out = append(out, args[0], "--retry-lock", retryLockArg(retryLockWait))
	return append(out, args[1:]...)
}

// run executes `restic <args...>` against repo. stdin, if non-nil, is piped
// to the child's standard input (used for streamed backups). Stdout and
// stderr are captured separately; a non-zero exit produces a *resticError
// carrying the exit code and the head of stderr, truncated to a cap.
//
// When the command finds the repository locked (exit 11) and its context is
// still alive, run clears stale locks with a plain `restic unlock` and runs
// the command once more, this time waiting for the lock. A plain unlock
// removes only locks restic itself calls stale: older than 30 minutes, or made
// on this host by a process that is gone. It never takes a live lock, and
// ballast never passes --remove-all. A command with stdin is never run twice,
// because its input is already partly read.
func (r *Restic) run(ctx context.Context, repo Repo, stdin io.Reader, args ...string) (runResult, error) {
	var stdout bytes.Buffer
	res, err := r.runTo(ctx, repo, stdin, &stdout, args...)
	res.Stdout = stdout.Bytes()
	return res, err
}

// runTo is run for a command whose output goes to stdout as it comes, and not
// into the result. restic takes its lock before it prints anything, so a second
// attempt does not repeat what stdout has.
func (r *Restic) runTo(ctx context.Context, repo Repo, stdin io.Reader, stdout io.Writer, args ...string) (runResult, error) {
	res, err := r.runOnce(ctx, repo, stdin, stdout, args)
	if stdin != nil || ctx.Err() != nil || !errors.Is(err, ErrLocked) {
		return res, err
	}

	if _, uerr := r.runOnce(ctx, repo, nil, io.Discard, []string{"unlock"}); uerr != nil {
		r.Logger.Warn("restic unlock after a locked repository failed, retrying the command anyway", "error", uerr)
	}
	if ctx.Err() != nil {
		return res, err
	}
	if out, ok := stdout.(*bytes.Buffer); ok {
		out.Reset()
	}
	return r.runOnce(ctx, repo, nil, stdout, withRetryLock(args))
}

// runOnce starts one restic child and waits for it. A cancelled context sends
// the child SIGTERM, so restic removes its own lock, and kills it only after
// termGrace.
//
// The copy into the child's stdin is runOnce's own. Given as cmd.Stdin, a dump
// that is silent would hold a call whose child has long failed: os/exec waits
// for its copy to come back from Read, WaitDelay or not. So runOnce returns
// once the child has exited, and stdin can still be in Read then. The caller
// ends that Read.
func (r *Restic) runOnce(ctx context.Context, repo Repo, stdin io.Reader, stdout io.Writer, args []string) (runResult, error) {
	env, cleanup, err := r.childEnv(repo)
	if err != nil {
		return runResult{}, err
	}
	defer cleanup()

	cmd := exec.CommandContext(ctx, r.binary, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = termGrace
	cmd.Env = env

	stderr := newStderrScan()
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	var stdinPipe io.WriteCloser
	if stdin != nil {
		if stdinPipe, err = cmd.StdinPipe(); err != nil {
			return runResult{}, fmt.Errorf("engine: restic stdin: %w", err)
		}
	}
	copied := make(chan error, 1)
	runErr := cmd.Start()
	if runErr == nil {
		if stdin != nil {
			go func() {
				_, cerr := io.Copy(stdinPipe, stdin)
				copied <- cerr // before the close, so it is there once the child sees the end
				_ = stdinPipe.Close()
			}()
		}
		runErr = cmd.Wait()
	}
	if runErr == nil && stdin != nil {
		// Exit 0 is a success only when the child had all of its input.
		select {
		case runErr = <-copied:
		default:
			runErr = errors.New("exited before it had read its input to the end")
		}
	}

	stderr.end()
	res := runResult{Stderr: stderr}
	if runErr == nil {
		return res, nil
	}

	exitCode := exitNoExit
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		exitCode = exitErr.ExitCode()
	} else if errors.Is(runErr, exec.ErrWaitDelay) {
		exitCode = exitOK
	}

	return res, &resticError{
		command:   strings.Join(args, " "),
		exitCode:  exitCode,
		signalled: stderr.signal,
		stderr:    stderr.message(),
		cause:     runErr,
		ctxErr:    ctx.Err(),
	}
}

// childEnv builds the environment for one restic child process: the
// repository location, the password (via a 0600 temp file, so it never
// appears on argv or in a log line), and any backend credentials from
// repo.Env, layered over the calling process's own environment. The
// returned cleanup func removes the password file and must be called once
// the child process has exited.
func (r *Restic) childEnv(repo Repo) (env []string, cleanup func(), err error) {
	password, err := repo.Password()
	if err != nil {
		return nil, func() {}, fmt.Errorf("engine: resolve repository password: %w", err)
	}

	passwordFile, err := writePasswordFile(password)
	if err != nil {
		return nil, func() {}, err
	}
	cleanup = func() { _ = os.Remove(passwordFile) }

	overrides := make(map[string]string, len(repo.Env)+2)
	overrides["RESTIC_REPOSITORY"] = repo.URL
	overrides["RESTIC_PASSWORD_FILE"] = passwordFile
	for k, v := range repo.Env {
		overrides[k] = v
	}

	// Strip any password restic would otherwise also accept, so our temp
	// file is the only source of it regardless of what the calling
	// process's own environment happens to carry.
	strip := []string{"RESTIC_PASSWORD", "RESTIC_PASSWORD_COMMAND"}

	return mergeEnv(os.Environ(), overrides, strip), cleanup, nil
}

// writePasswordFile writes password to a new 0600 temporary file and
// returns its path. The caller is responsible for removing it.
func writePasswordFile(password string) (string, error) {
	f, err := os.CreateTemp("", "ballast-restic-password-*")
	if err != nil {
		return "", fmt.Errorf("engine: create password file: %w", err)
	}
	path := f.Name()

	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(path)
		return "", fmt.Errorf("engine: chmod password file: %w", err)
	}
	if _, err := f.WriteString(password); err != nil {
		f.Close()
		os.Remove(path)
		return "", fmt.Errorf("engine: write password file: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("engine: close password file: %w", err)
	}
	return path, nil
}

// mergeEnv returns base with each key in strip or overrides removed, then
// overrides appended (sorted, for a deterministic result). Removing
// conflicting keys first means an override always wins, regardless of how
// the OS environment lists duplicate keys.
func mergeEnv(base []string, overrides map[string]string, strip []string) []string {
	drop := make(map[string]bool, len(overrides)+len(strip))
	for k := range overrides {
		drop[k] = true
	}
	for _, k := range strip {
		drop[k] = true
	}

	merged := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok && drop[k] {
			continue
		}
		merged = append(merged, kv)
	}

	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		merged = append(merged, k+"="+overrides[k])
	}
	return merged
}

// urlCredentials matches the user and password in front of a URL's host, up to
// the last "@" of the word.
var urlCredentials = regexp.MustCompile(`://[^\s"<>]*@`)

// urlParseError matches what restic says about a URL that does not parse, from
// its "Fatal:", if there is one, to the end of the line. Where the password
// ends in such a URL is anybody's guess, and Go quotes a piece of it a second
// time as the reason (invalid port ":hun" after host), so all of it goes. The
// quotes are escaped where restic reports in JSON. A quoted absolute path is no
// URL and stays.
var urlParseError = regexp.MustCompile(`(?:Fatal: .*)?\bparse \\*"(?:[^/]|//).*`)

const urlNotValid = "the repository URL is not valid. It is not shown, because it can hold a password. Percent-encode the special characters in its user and password."

// HideURLCredentials replaces the user and password of every URL in text, and
// leaves out a URL that is not valid. A repository URL can carry them
// (rest:https://user:password@host/), and restic repeats the URL in some of its
// errors, which go on to logs, records and notifications.
func HideURLCredentials(text string) string {
	text = urlParseError.ReplaceAllLiteralString(text, urlNotValid)
	return urlCredentials.ReplaceAllString(text, "://***@")
}

// truncateOutput trims surrounding whitespace from s and caps it at max
// bytes, keeping the head and dropping the rest, so a large stderr blob
// can't blow up an error message.
func truncateOutput(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) > max {
		s = s[:max] + "... (truncated)"
	}
	return s
}
