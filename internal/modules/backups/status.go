// Package backups is the in-app part of the backups module: the status checker of the api process.
// The dump and the off-server copy run in their own containers (docker/backup/backup.sh, the
// server compose file); this package only READS their status files from a read-only mount and
// alerts when the database has had no good backup for too long (CONTRIBUTING.md "Backups").
// Removing the module removes this folder, its hook files in internal/app and its blocks in the
// compose file and ./ops (MODULARITY.md).
package backups

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"time"
)

// The backup status files (docker/backup/backup.sh, status()), read by the status checker. In the
// status folder:
//
//   - "dump" and "copy" hold exactly one line each: the newest result of that kind, replaced
//     atomically (a retry's FAILED line replaces an earlier OK);
//   - "history" holds the lines of both kinds, appended, trimmed to the newest 200.
//
// A line is "<UTC time> <kind> <result> step=<step> class=<class> try=<i/n|-/-> file=<name|->"
// followed, on a FAILED line only, by ": <message>". The time is date -u +%Y-%m-%dT%H:%M:%SZ.

// Kind is the kind of a backup status line: the local dump or the off-server copy.
type Kind string

const (
	KindDump Kind = "dump"
	KindCopy Kind = "copy"
)

// Kinds are the kinds the check reads, in its order.
var Kinds = []Kind{KindDump, KindCopy}

// Result is the result of a backup status line.
type Result string

const (
	ResultOK     Result = "OK"
	ResultFailed Result = "FAILED"
)

// Problem is why a kind has no good backup ("" = it has one).
type Problem string

const (
	ProblemNone Problem = ""
	// The newest OK line is StaleHours old or older.
	ProblemStale Problem = "STALE"
	// The status (kind file and history) holds no OK line of the kind.
	ProblemNever Problem = "NEVER"
	// The kind file does not exist.
	ProblemMissing Problem = "MISSING"
	// The kind file (or the status folder) cannot be read, or is too large to be a status file.
	ProblemUnreadable Problem = "UNREADABLE"
	// The kind file is not exactly one status line of its kind.
	ProblemUnparsable Problem = "UNPARSABLE"
	// The kind file's newest line is not OK and the history, needed for the last good time, cannot
	// be read.
	ProblemHistoryUnreadable Problem = "HISTORY_UNREADABLE"
	// A status time is in the future (clock trouble).
	ProblemFuture Problem = "FUTURE"
	// The status folder is not there (production-like environments only).
	ProblemFolderMissing Problem = "FOLDER_MISSING"
)

// The names of the status files in the status folder (backup.sh's status()).
const (
	backupHistoryFile = "history"
	// A kind file is one line of well under 200 bytes; the history at most 200 of them.
	backupKindFileMaxBytes    = 4 << 10
	backupHistoryFileMaxBytes = 256 << 10
	// FutureTolerance: a status time up to this far after the check's "now" is not clock
	// trouble (the check takes now, then reads; a backup may write a line in between).
	FutureTolerance        = 5 * time.Minute
	backupStatusTimeLayout = "2006-01-02T15:04:05Z"
)

// backupStatusLineRe is the strict form of one status line. The file name never holds a colon, so
// the ": message" suffix starts at the first one after file=.
var backupStatusLineRe = regexp.MustCompile(
	`^([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z) (dump|copy) (OK|FAILED) ` +
		`step=([a-z]+) class=([A-Z0-9_]+|-) try=([0-9]+/[0-9]+|-/-) file=([^\s:]+)(: .+)?$`)

// The fields of an OK line as backup.sh writes it: the check step, no class, a numbered try.
const (
	backupOKStep        = "check"
	backupNoClass       = "-"
	backupUnnumberedTry = "-/-"
)

// backupDumpNameRe is the dump name pattern (PAT in backup.sh).
var backupDumpNameRe = regexp.MustCompile(`^db-[0-9]{8}T[0-9]{6}Z\.dump$`)

// StatusLine is a parsed status line: only what the check needs (the class, the step, the
// file name and the message are checked for form, never kept: no alert ever carries them).
type StatusLine struct {
	Time   time.Time
	Kind   Kind
	Result Result
}

// ParseStatusLine parses one status line (without its newline). An OK line must be exactly
// "OK step=check class=- try=<i/n> file=<dump name>" with no message; a FAILED line must carry its
// ": message". Anything else is an error.
func ParseStatusLine(line string) (StatusLine, error) {
	m := backupStatusLineRe.FindStringSubmatch(line)
	if m == nil {
		return StatusLine{}, errors.New("not a backup status line")
	}
	t, err := time.Parse(backupStatusTimeLayout, m[1])
	if err != nil {
		return StatusLine{}, errors.New("not a backup status time")
	}
	out := StatusLine{Time: t.UTC(), Kind: Kind(m[2]), Result: Result(m[3])}
	step, class, try, file, message := m[4], m[5], m[6], m[7], m[8]
	switch out.Result {
	case ResultOK:
		if step != backupOKStep || class != backupNoClass || try == backupUnnumberedTry || message != "" || !backupDumpNameRe.MatchString(file) {
			return StatusLine{}, errors.New("not a backup OK line")
		}
	case ResultFailed:
		if message == "" {
			return StatusLine{}, errors.New("a backup FAILED line without its message")
		}
	default:
		return StatusLine{}, fmt.Errorf("unknown backup result")
	}
	return out, nil
}

// KindStatus is what the status says about one kind: the newest good time it shows (nil when
// it shows none, or cannot tell) and the problem ("" = a good one newer than the stale bound).
type KindStatus struct {
	LastGood *time.Time
	Problem  Problem
}

// errBackupStatusTooLarge marks a status file over its size bound (UNREADABLE).
var errBackupStatusTooLarge = errors.New("backup status file too large")

// readBackupStatusFile reads name from fsys up to max bytes.
func readBackupStatusFile(fsys fs.FS, name string, max int64) (string, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return "", err
	}
	if int64(len(b)) > max {
		return "", errBackupStatusTooLarge
	}
	return string(b), nil
}

// ReadKindStatus reads the status of kind from the status folder fsys at now (fail closed):
//
//  1. the kind file: missing is MISSING; a read error or over 4 KiB is UNREADABLE; not exactly one
//     line of this kind is UNPARSABLE;
//  2. an OK kind line is the last good time; otherwise the history gives it (the newest OK line of
//     this kind; lines that do not parse are skipped, which can only hide an OK, never invent one),
//     and a history that cannot be read is HISTORY_UNREADABLE;
//  3. a considered line more than FutureTolerance after now is FUTURE;
//  4. no OK line is NEVER; a last good time staleAfter old or older is STALE.
//
// The first problem found wins; the last good time is still reported when the history shows one.
func ReadKindStatus(fsys fs.FS, kind Kind, now time.Time, staleAfter time.Duration) KindStatus {
	now = now.UTC()
	latest := now.Add(FutureTolerance)
	var st KindStatus

	raw, err := readBackupStatusFile(fsys, string(kind), backupKindFileMaxBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		st.Problem = ProblemMissing
	case err != nil:
		st.Problem = ProblemUnreadable
	default:
		text := strings.TrimSuffix(raw, "\n")
		line, perr := ParseStatusLine(text)
		switch {
		case text == "" || strings.Contains(text, "\n") || perr != nil || line.Kind != kind:
			st.Problem = ProblemUnparsable
		case line.Time.After(latest):
			st.Problem = ProblemFuture
		case line.Result == ResultOK:
			t := line.Time
			st.LastGood = &t
			if now.Sub(t) >= staleAfter {
				st.Problem = ProblemStale
			}
			return st
		}
	}

	history, herr := readBackupStatusFile(fsys, backupHistoryFile, backupHistoryFileMaxBytes)
	if herr != nil {
		if st.Problem == ProblemNone {
			st.Problem = ProblemHistoryUnreadable
		}
		return st
	}
	for _, text := range strings.Split(history, "\n") {
		line, perr := ParseStatusLine(text)
		if perr != nil || line.Kind != kind {
			continue
		}
		if line.Time.After(latest) {
			if st.Problem == ProblemNone {
				st.Problem = ProblemFuture
			}
			continue
		}
		if line.Result == ResultOK && (st.LastGood == nil || line.Time.After(*st.LastGood)) {
			t := line.Time
			st.LastGood = &t
		}
	}
	if st.Problem != ProblemNone {
		return st
	}
	if st.LastGood == nil {
		st.Problem = ProblemNever
	} else if now.Sub(*st.LastGood) >= staleAfter {
		st.Problem = ProblemStale
	}
	return st
}
