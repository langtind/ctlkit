package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/langtind/ctlkit"
	"github.com/langtind/ctlkit/keystore"
)

// moveFormat names the line that Move writes and Receive reads. A change
// that an older Receive could not read gets a new number. A field that it
// can leave out does not.
const moveFormat = "login/1"

// moved is a login on its way from one machine to another, as one JSON
// line. Session is the stored value as it is, so a login of any shape moves
// unchanged: a session with Extra, one with no refresh token, or a bare
// token from an older version of a tool.
type moved struct {
	Format  string `json:"ctlkit"`
	Program string `json:"program"`
	Session string `json:"session"`
}

// maxMoved is far more than any stored login. More than that is not one.
const maxMoved = 1 << 20

var (
	formatName  = regexp.MustCompile(`^login/[0-9]{1,4}$`)
	programName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
)

// Move writes the stored login to w as one JSON line, for Receive on
// another machine, and then removes it here. A service that hands out a new
// refresh token at every renewal ends a login that two machines renew, so a
// login is moved, never copied.
//
// It holds the renew lock from the read to the removal, so that no run
// renews the login while it moves. The login is removed only once the whole
// line was written. After an error it is still here. program is the name of
// the tool, and Receive refuses a line from another.
func (m *Manager) Move(ctx context.Context, w io.Writer, program string) error {
	unlock, err := m.lock(ctx)
	if err != nil {
		return fmt.Errorf("move the login: %w", err)
	}
	defer unlock()

	raw, err := m.Store.Get()
	switch {
	case errors.Is(err, keystore.ErrNotFound) || (err == nil && raw == ""):
		return ErrNotLoggedIn
	case err != nil:
		return fmt.Errorf("read the stored login: %w", err)
	case !utf8.ValidString(raw):
		// JSON would replace what is not text, and the login would arrive
		// changed.
		return errors.New("the stored login is not text, so it cannot be moved: log in on the other machine instead")
	}
	line, err := json.Marshal(moved{Format: moveFormat, Program: program, Session: raw})
	if err != nil {
		return fmt.Errorf("move the login: %w", err)
	}
	if err := writeAll(w, append(line, '\n')); err != nil {
		return fmt.Errorf("write the login: %w. It is still stored here", err)
	}
	if err := m.Store.Delete(); err != nil {
		return ctlkit.Errorf(ctlkit.KindFailure, "the login was sent, but removing it here failed: %w", err).
			WithHint(`run "%s logout" here at once, so that only the other machine has the login.`, program)
	}
	return nil
}

// writeAll writes all of data to w, and flushes w when it buffers.
func writeAll(w io.Writer, data []byte) error {
	n, err := w.Write(data)
	if err == nil && n < len(data) {
		err = io.ErrShortWrite
	}
	if f, ok := w.(interface{ Flush() error }); ok && err == nil {
		err = f.Flush()
	}
	return err
}

// Receive stores a login that Move wrote on another machine. line is what
// Move wrote, and program the name of the tool.
//
// What is not such a line, or is one for another program, is refused as a
// usage error, and no error repeats any of it. A login stored here already
// is kept, and the one that came in refused as a conflict, unless replace is
// true or the stored login has ended. The login that came in is already gone
// from the other machine, so a stored login that can no longer be used is
// not worth losing it for. replaced says whether a stored login was
// replaced. It holds the renew lock while it looks and stores.
func (m *Manager) Receive(ctx context.Context, line []byte, program string, replace bool) (replaced bool, err error) {
	raw, err := readMoved(line, program)
	if err != nil {
		return false, err
	}
	unlock, err := m.lock(ctx)
	if err != nil {
		return false, ctlkit.Errorf(ctlkit.KindOf(err), "receive the login: %w", err).WithHint("%s", lostHint(program))
	}
	defer unlock()

	old, err := m.Store.Get()
	switch {
	case errors.Is(err, keystore.ErrNotFound) || (err == nil && old == ""):
	case err != nil:
		return false, ctlkit.Errorf(ctlkit.KindOf(err), "read the login stored here: %w. The login that came in was not stored", err).
			WithHint("%s", lostHint(program))
	case !replace && !m.ended(ctx, old):
		return false, ctlkit.Errorf(ctlkit.KindConflict, "a login is stored here already, and is kept. The one that came in was not stored").
			WithHint(`pass --replace to replace a stored login, and run "%s status" here before a move. %s`, program, lostHint(program))
	default:
		replaced = true
	}
	if err := m.Store.Set(raw); err != nil {
		return false, ctlkit.Errorf(ctlkit.KindOf(err), "store the login: %w", err).WithHint("%s", lostHint(program))
	}
	return replaced, nil
}

// ended reports whether a stored login can no longer be used: its access
// token has run out and the service said no to renewing it, or there is
// nothing to renew it with. A renewal that fails for another reason says
// nothing about the login, which then counts as alive. A renewal that works
// is stored, since a service that rotates refresh tokens has ended the old
// one. The caller holds the renew lock.
func (m *Manager) ended(ctx context.Context, raw string) bool {
	var s Session
	if !strings.HasPrefix(raw, "{") || json.Unmarshal([]byte(raw), &s) != nil || s.AccessToken == "" {
		// A bare token from an older version: nothing says when it ends.
		return false
	}
	if m.fresh(s) {
		return false
	}
	if (m.Renew == nil && m.RenewFrom == nil) || s.RefreshToken == "" {
		return true
	}
	if !s.RefreshExpires.IsZero() && !m.now().Before(s.RefreshExpires) {
		return true
	}
	var renewed Session
	var err error
	if m.RenewFrom != nil {
		renewed, err = m.RenewFrom(ctx, s)
	} else {
		renewed, err = m.Renew(ctx, s.RefreshToken)
	}
	if err != nil {
		return ctlkit.KindOf(err) == ctlkit.KindAuth
	}
	if renewed.AccessToken != "" && renewed.RefreshToken != "" {
		_ = m.Save(renewed)
	}
	return false
}

// readMoved checks a line from Move and returns the login in it. No error
// holds any of the line, since it may be a login.
func readMoved(line []byte, program string) (string, error) {
	text := strings.TrimSpace(string(line))
	if text == "" {
		return "", ctlkit.Usagef("nothing came in on stdin, so nothing was stored").
			WithHint(`pipe "%[1]s login move" on the other machine into "%[1]s login receive" here. When login move failed, the login is still there.`, program)
	}
	notALogin := ctlkit.Usagef(`stdin does not hold a login from "%s login move", and what it holds is not shown`, program).
		WithHint(`pipe "%[1]s login move" on the other machine into "%[1]s login receive" here, and nothing else.`, program)

	var in moved
	dec := json.NewDecoder(strings.NewReader(text))
	if len(text) > maxMoved || dec.Decode(&in) != nil || !errors.Is(dec.Decode(new(json.RawMessage)), io.EOF) {
		return "", notALogin
	}
	switch {
	case in.Format != moveFormat && formatName.MatchString(in.Format):
		return "", ctlkit.Usagef("the login came as %s, and this %s reads %s", in.Format, program, moveFormat).
			WithHint(`use the same version of %s on both machines. %s`, program, lostHint(program))
	case in.Format != moveFormat:
		return "", notALogin
	case in.Program != program && programName.MatchString(in.Program):
		return "", ctlkit.Usagef("the login that came in is for %s, and this is %s", in.Program, program).
			WithHint(`only "%s login receive" takes it. %s`, in.Program, lostHint(in.Program))
	case in.Program != program || in.Session == "":
		return "", notALogin
	}
	return in.Session, nil
}

// lostHint says what to do about a login that was sent and not stored: the
// machine it came from removed it once it was written, so it is in neither
// place.
func lostHint(program string) string {
	return fmt.Sprintf(`The machine the login came from removed it when it was sent, so log in again with "%s login" where it is needed.`, program)
}

// isTerminal reports whether a stream is a terminal. A login is never
// written to one or read from one, where it would be on the screen. Tests
// replace it.
var isTerminal = func(stream any) bool {
	f, ok := stream.(interface{ Fd() uintptr })
	return ok && term.IsTerminal(int(f.Fd()))
}

// where says where the login of a program is kept, with the profile when it
// is not the default.
func where(program string) string {
	text := keystore.Describe(program)
	if profile := keystore.CurrentProfile(program); profile != keystore.DefaultProfile {
		text += ", profile " + profile
	}
	return text
}

// MoveCommand is "login move" for a tool's command table. It runs Move on
// stdout, and refuses when stdout is a terminal. program is the name of the
// tool. Put it next to login.
func MoveCommand(m *Manager, program string) ctlkit.Command {
	pipe := program + " login move | ssh <host> " + program + " login receive"
	return ctlkit.Command{
		Name:    "login move",
		Summary: "Move the stored login to another machine, through a pipe into login receive there",
		Long: `Writes the stored login to stdout as one line, and then removes it here, so that it lives on one machine only. Pipe it straight into "` + program + ` login receive" on the other machine:

  ` + pipe + `

Each side takes its own --profile. A service that hands out a new refresh token at every renewal ends a login that two machines renew, so a login is moved and never copied.

It refuses to write to a terminal, holds the renew lock while it moves, and removes the login here only once the whole line was written. Run "` + program + ` status" on the other machine first: when receiving fails there, the login is on neither machine, and you log in again.`,
		Run: func(ctx context.Context, c *ctlkit.Call) error {
			if isTerminal(c.Stdout) {
				return ctlkit.Usagef("refusing to write the login to a terminal").
					WithHint(`pipe it into "%s login receive" on the other machine: %s`, program, pipe)
			}
			if err := m.Move(ctx, c.Stdout, program); err != nil {
				if errors.Is(err, ErrNotLoggedIn) {
					return ctlkit.Authf("%w", err).WithHint(`no login is stored in %s to move. Log in with "%s login" on the machine that needs it.`, where(program), program)
				}
				return err
			}
			c.Note("Moved the login out of %s. If receiving fails, log in again there.", where(program))
			return nil
		},
	}
}

// received is what login receive prints: where the login went, and nothing
// of the login itself.
type received struct {
	Program string `json:"program"`
	Profile string `json:"profile"`
	// StoredIn is where the login is kept now, as keystore.Describe says.
	StoredIn string `json:"storedIn"`
	// Replaced is true when a login stored here before was replaced.
	Replaced bool `json:"replaced"`
}

// ReceiveCommand is "login receive" for a tool's command table. It runs
// Receive on stdin, and refuses when stdin is a terminal. program is the
// name of the tool. Put it next to login.
func ReceiveCommand(m *Manager, program string) ctlkit.Command {
	pipe := program + " login move | ssh <host> " + program + " login receive"
	return ctlkit.Command{
		Name:    "login receive",
		Summary: "Store a login that login move sent from another machine",
		Long: `Reads the line that "` + program + ` login move" wrote on another machine from stdin, and stores the login in it here, under the profile chosen on this machine:

  ` + pipe + `

It refuses to read from a terminal, and refuses a line for another program or anything else without showing what it read. A login stored here already is kept unless --replace is given, or it has ended: its access token has run out and the service refuses to renew it. The machine the login came from removed it once it was sent, so when receiving fails, log in again.`,
		Flags: []ctlkit.Flag{
			{Name: "replace", Kind: ctlkit.Bool, Help: "replace a login that is stored here already"},
			ctlkit.JSONFlag,
		},
		Run: func(ctx context.Context, c *ctlkit.Call) error {
			if isTerminal(c.Program.Stdin) {
				return ctlkit.Usagef("refusing to read a login from a terminal").
					WithHint(`pipe "%s login move" on the other machine into it: %s`, program, pipe)
			}
			line, err := c.ReadAll()
			if err != nil {
				return fmt.Errorf("read stdin: %w", err)
			}
			replaced, err := m.Receive(ctx, line, program, c.Bool("replace"))
			if err != nil {
				return err
			}
			out := received{Program: program, Profile: keystore.CurrentProfile(program), StoredIn: keystore.Describe(program), Replaced: replaced}
			return c.Print(out, func(w io.Writer) {
				fmt.Fprintf(w, "Received the login. It is in %s.\n", where(program))
				if replaced {
					fmt.Fprintln(w, "It replaced the login that was stored here.")
				}
			})
		},
	}
}
