package session

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/langtind/ctlkit"
	"github.com/langtind/ctlkit/keystore"
)

// secretPart is in every login the tests move. It must never show up in
// an error, a note or anything a command prints, except the line itself.
const secretPart = "made-up-refresh-7f3c"

// movable is a stored login with every part a session can have.
var movable = Session{
	AccessToken:    "made-up-access",
	AccessExpires:  now.Add(time.Hour),
	RefreshToken:   secretPart,
	RefreshExpires: now.Add(90 * 24 * time.Hour),
	Extra:          map[string]string{"deviceId": "DEV-1"},
}

// keyringEnv makes the environment say the system keyring and the default
// profile, whatever the shell that runs the tests has set.
func keyringEnv(t *testing.T) {
	t.Helper()
	t.Setenv(keystore.EnvKind, "")
	t.Setenv(keystore.EnvDir, "")
	t.Setenv("PETCTL_PROFILE", "")
}

// storeWith returns a manager over a store in memory that holds s, or
// nothing when s is the zero session.
func storeWith(t *testing.T, s Session) (*Manager, *keystore.Memory) {
	t.Helper()
	store := &keystore.Memory{}
	m := &Manager{Store: store, LockPath: filepath.Join(t.TempDir(), "renew.lock")}
	if s.AccessToken != "" {
		if err := m.Save(s); err != nil {
			t.Fatal(err)
		}
	}
	return m, store
}

// mover is a tool with login move and login receive over m.
func mover(m *Manager) *ctlkit.Program {
	p := ctlkit.New("petctl", "look after the pets", ctlkit.Build{Version: "1.2.3"})
	p.Skill = fstest.MapFS{"SKILL.md": {Data: []byte("---\nname: petctl\n---\n")}}
	p.Interactive = false
	p.Commands = []ctlkit.Command{MoveCommand(m, "petctl"), ReceiveCommand(m, "petctl")}
	return p
}

// run runs p as ctltest.Run does: stdin from a string, no terminal. ctltest
// cannot be used here, since it imports this package.
func run(p *ctlkit.Program, stdin string, args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	p.Stdin, p.Stdout, p.Stderr = strings.NewReader(stdin), &out, &errOut
	code = p.Run(args)
	return code, out.String(), errOut.String()
}

// oneJSON fails unless s is one JSON document, and decodes it into v.
func oneJSON(t *testing.T, s string, v any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	if err := dec.Decode(v); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, s)
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		t.Fatalf("stdout holds more than one JSON document:\n%s", s)
	}
}

type errorDocument struct {
	Error struct{ Kind, Message, Hint string } `json:"error"`
}

// noSecret fails when any of texts holds the secret part of the login.
func noSecret(t *testing.T, what string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if strings.Contains(text, secretPart) {
			t.Errorf("%s shows the login: %q", what, text)
		}
	}
}

func TestAMovedLoginArrivesWholeAndLeavesTheFirstMachine(t *testing.T) {
	keyringEnv(t)
	from, fromStore := storeWith(t, movable)
	to, toStore := storeWith(t, Session{})
	sent := fromStore.Secret

	code, line, stderr := run(mover(from), "", "login", "move")
	if code != 0 || stderr != "Note: Moved the login out of the system keyring. If receiving fails, log in again there.\n" {
		t.Fatalf("move: exit = %d, stderr = %q", code, stderr)
	}
	if fromStore.Secret != "" {
		t.Error("the login is still on the machine it was moved from")
	}
	if strings.Count(line, "\n") != 1 || !strings.HasSuffix(line, "\n") {
		t.Errorf("move wrote more or less than one line: %q", line)
	}
	var doc map[string]string
	if err := json.Unmarshal([]byte(line), &doc); err != nil || doc["ctlkit"] != "login/1" || doc["program"] != "petctl" || doc["session"] != sent || len(doc) != 3 {
		t.Errorf("the line = %v, %v", doc, err)
	}

	code, stdout, stderr := run(mover(to), line, "login", "receive", "--json")
	var got received
	oneJSON(t, stdout, &got)
	if code != 0 || stderr != "" || got != (received{Program: "petctl", Profile: "default", StoredIn: "the system keyring"}) {
		t.Errorf("receive: exit = %d, stderr = %q, printed = %+v", code, stderr, got)
	}
	noSecret(t, "receive", stdout, stderr)
	if toStore.Secret != sent {
		t.Errorf("stored %q, want what was sent, %q", toStore.Secret, sent)
	}
	if s, err := to.Load(); err != nil || s.RefreshToken != secretPart || s.Extra["deviceId"] != "DEV-1" || !s.RefreshExpires.Equal(movable.RefreshExpires) {
		t.Errorf("the received login = %+v, %v", s, err)
	}
}

func TestALoginMovesBetweenTwoFileStoresWithKeysOfTheirOwn(t *testing.T) {
	key := func(b string) string { return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(b, 32))) }
	here, there := t.TempDir(), t.TempDir()
	m := &Manager{Store: keystore.Keyring("petctl", "token")}
	side := func(dir, k, profile string) {
		t.Setenv(keystore.EnvKind, "")
		t.Setenv(keystore.EnvDir, dir)
		t.Setenv(keystore.EnvKey, key(k))
		t.Setenv("PETCTL_PROFILE", profile)
		m.LockPath = LockFile("petctl")
	}

	side(here, "a", "")
	if err := m.Save(movable); err != nil {
		t.Fatal(err)
	}
	var line bytes.Buffer
	if err := m.Move(context.Background(), &line, "petctl"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Load(); !errors.Is(err, ErrNotLoggedIn) {
		t.Errorf("after the move, the first machine has: %v", err)
	}

	side(there, "b", "kari")
	code, stdout, stderr := run(mover(m), line.String(), "login", "receive")
	want := "Received the login. It is in an encrypted file in " + filepath.Join(there, "petctl") + ", profile kari.\n"
	if code != 0 || stdout != want {
		t.Fatalf("receive: exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	if s, err := m.Load(); err != nil || s.RefreshToken != secretPart || s.Extra["deviceId"] != "DEV-1" {
		t.Errorf("received = %+v, %v", s, err)
	}
	stored, err := os.ReadFile(filepath.Join(there, "petctl", "profiles", "kari", "token"))
	if err != nil || bytes.Contains(stored, []byte(secretPart)) {
		t.Errorf("the received login is not sealed in the file store: %v", err)
	}
}

// failingWriter takes the first n bytes and then fails, as a pipe that was
// closed does.
type failingWriter struct {
	n     int
	short bool
	got   bytes.Buffer
}

func (w *failingWriter) Write(p []byte) (int, error) {
	if len(p) <= w.n {
		return w.got.Write(p)
	}
	w.got.Write(p[:w.n])
	if w.short {
		return w.n, nil
	}
	return w.n, errors.New("write |1: broken pipe")
}

// flushFails buffers the line and fails to send it.
type flushFails struct{ bytes.Buffer }

func (f *flushFails) Flush() error { return errors.New("write |1: broken pipe") }

func TestMoveRemovesTheLoginOnlyAfterTheWholeLineIsWritten(t *testing.T) {
	writers := map[string]io.Writer{
		"a pipe that is closed":         &failingWriter{},
		"a pipe that closes in the end": &failingWriter{n: 40},
		"a short write":                 &failingWriter{n: 40, short: true},
		"a buffer that is not flushed":  &flushFails{},
	}
	for name, w := range writers {
		m, store := storeWith(t, movable)
		before := store.Secret
		err := m.Move(context.Background(), w, "petctl")
		if err == nil || !strings.Contains(err.Error(), "It is still stored here") {
			t.Errorf("%s: err = %v", name, err)
		}
		if store.Secret != before {
			t.Errorf("%s: the login was removed although it was not sent whole", name)
		}
		if err != nil {
			noSecret(t, name+": the error", err.Error())
		}
	}
}

func TestMoveRefusesATerminalAndReceiveRefusesOne(t *testing.T) {
	keyringEnv(t)
	restore := isTerminal
	t.Cleanup(func() { isTerminal = restore })

	// run gives the program a strings.Reader for stdin and a
	// bytes.Buffer for stdout, so the type tells the two apart.
	isTerminal = func(stream any) bool { _, ok := stream.(*bytes.Buffer); return ok }
	m, store := storeWith(t, movable)
	before := store.Secret
	code, stdout, stderr := run(mover(m), "", "login", "move")
	if code != 2 || stdout != "" || !strings.Contains(stderr, "refusing to write the login to a terminal") || !strings.Contains(stderr, "petctl login move | ssh <host> petctl login receive") {
		t.Errorf("move to a terminal: exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	if store.Secret != before {
		t.Error("move to a terminal removed the login")
	}

	isTerminal = func(stream any) bool { _, ok := stream.(*strings.Reader); return ok }
	line := movedLine(t, "petctl", "x")
	to, toStore := storeWith(t, Session{})
	code, stdout, stderr = run(mover(to), line, "login", "receive")
	if code != 2 || stdout != "" || !strings.Contains(stderr, "refusing to read a login from a terminal") || toStore.Secret != "" {
		t.Errorf("receive from a terminal: exit = %d, stdout = %q, stderr = %q, stored = %q", code, stdout, stderr, toStore.Secret)
	}
}

// movedLine is the line move writes, with a login that holds the secret
// part.
func movedLine(t *testing.T, program, version string) string {
	t.Helper()
	data, err := json.Marshal(map[string]string{"ctlkit": "login/1", "program": program, "session": `{"accessToken":"` + version + `","refreshToken":"` + secretPart + `"}`})
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

func TestReceiveRefusesWhatIsNotALoginForThisProgramWithoutShowingIt(t *testing.T) {
	keyringEnv(t)
	tests := map[string]struct {
		stdin, message string
	}{
		"nothing":            {"", "nothing came in on stdin"},
		"only white space":   {"\n \n", "nothing came in on stdin"},
		"another program":    {movedLine(t, "dogctl", "x"), "the login that came in is for dogctl, and this is petctl"},
		"a newer version":    {strings.Replace(movedLine(t, "petctl", "x"), "login/1", "login/2", 1), "the login came as login/2, and this petctl reads login/1"},
		"a bare token":       {secretPart + "\n", "does not hold a login"},
		"a number":           {"1234" + "5678\n", "does not hold a login"},
		"a JSON string":      {`"` + secretPart + `"` + "\n", "does not hold a login"},
		"the wrong type":     {`{"ctlkit":"login/1","program":"petctl","session":12345678}` + "\n", "does not hold a login"},
		"no session":         {`{"ctlkit":"login/1","program":"petctl"}` + "\n", "does not hold a login"},
		"no version":         {`{"program":"petctl","session":"` + secretPart + `"}` + "\n", "does not hold a login"},
		"a strange version":  {`{"ctlkit":"` + secretPart + `","program":"petctl","session":"x"}` + "\n", "does not hold a login"},
		"a strange program":  {`{"ctlkit":"login/1","program":"` + secretPart + `!","session":"x"}` + "\n", "does not hold a login"},
		"two lines":          {movedLine(t, "petctl", "a") + movedLine(t, "petctl", "b"), "does not hold a login"},
		"a line cut short":   {movedLine(t, "petctl", "x")[:50], "does not hold a login"},
		"far too much":       {strings.Repeat(secretPart, maxMoved/len(secretPart)+1), "does not hold a login"},
		"something after it": {movedLine(t, "petctl", "x") + secretPart, "does not hold a login"},
	}
	for name, tt := range tests {
		m, store := storeWith(t, Session{})
		code, stdout, stderr := run(mover(m), tt.stdin, "login", "receive")
		if code != 2 || stdout != "" || !strings.Contains(stderr, tt.message) {
			t.Errorf("%s: exit = %d, stdout = %q, stderr = %q", name, code, stdout, stderr)
		}
		noSecret(t, name, stdout, stderr)
		if store.Secret != "" {
			t.Errorf("%s: something was stored", name)
		}

		code, stdout, stderr = run(mover(m), tt.stdin, "login", "receive", "--json")
		var doc errorDocument
		oneJSON(t, stdout, &doc)
		if code != 2 || stderr != "" || doc.Error.Kind != "usage" || doc.Error.Hint == "" {
			t.Errorf("%s with --json: exit = %d, stderr = %q, error = %+v", name, code, stderr, doc.Error)
		}
		noSecret(t, name+" with --json", stdout)
	}
}

func TestReceiveKeepsAStoredLoginUnlessToldToReplaceIt(t *testing.T) {
	keyringEnv(t)
	m, store := storeWith(t, Session{AccessToken: "the login that was here", RefreshToken: "kept"})
	before := store.Secret
	line := movedLine(t, "petctl", "new")

	code, stdout, stderr := run(mover(m), line, "login", "receive")
	if code != 5 || stdout != "" || !strings.Contains(stderr, "a login is stored here already, and is kept") || !strings.Contains(stderr, "--replace") {
		t.Errorf("without --replace: exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	noSecret(t, "without --replace", stdout, stderr)
	if store.Secret != before {
		t.Errorf("the stored login was replaced without --replace")
	}

	code, stdout, stderr = run(mover(m), line, "login", "receive", "--replace", "--json")
	var got received
	oneJSON(t, stdout, &got)
	if code != 0 || !got.Replaced || stderr != "" {
		t.Errorf("with --replace: exit = %d, printed = %+v, stderr = %q", code, got, stderr)
	}
	if s, _ := m.Load(); s.AccessToken != "new" || s.RefreshToken != secretPart {
		t.Errorf("stored after --replace = %+v", s)
	}
	_, stdout, _ = run(mover(m), movedLine(t, "petctl", "newer"), "login", "receive", "--replace")
	if stdout != "Received the login. It is in the system keyring.\nIt replaced the login that was stored here.\n" {
		t.Errorf("with --replace in Markdown: %q", stdout)
	}
}

func TestReceiveReplacesAStoredLoginThatHasEnded(t *testing.T) {
	keyringEnv(t)
	ran := Session{AccessToken: "ran out", AccessExpires: now.Add(-time.Hour), RefreshToken: "refused"}
	for _, tc := range []struct {
		name     string
		stored   Session
		renew    error
		replaced bool
	}{
		{"the service refuses to renew it", ran, ctlkit.Authf("invalid_grant"), true},
		{"it has no refresh token", Session{AccessToken: "ran out", AccessExpires: now.Add(-time.Hour)}, nil, true},
		{"its refresh token ran out", Session{AccessToken: "ran out", AccessExpires: now.Add(-time.Hour), RefreshToken: "old", RefreshExpires: now.Add(-time.Minute)}, nil, true},
		{"the service cannot be reached", ran, ctlkit.Errorf(ctlkit.KindUnavailable, "no network"), false},
	} {
		m, store := storeWith(t, tc.stored)
		m.Now = func() time.Time { return now }
		m.Renew = func(context.Context, string) (Session, error) { return Session{}, tc.renew }
		before := store.Secret
		code, stdout, stderr := run(mover(m), movedLine(t, "petctl", "new"), "login", "receive")
		s, _ := m.Load()
		if tc.replaced && (code != 0 || s.AccessToken != "new" || !strings.Contains(stdout, "It replaced the login")) {
			t.Errorf("%s: exit = %d, stdout = %q, stderr = %q, stored = %+v", tc.name, code, stdout, stderr, s)
		}
		if !tc.replaced && (code != 5 || store.Secret != before) {
			t.Errorf("%s: exit = %d, stderr = %q, the stored login was replaced", tc.name, code, stderr)
		}
	}

	// A stored login the service still renews is kept, and so is the
	// renewal, since a rotating service ended the refresh token it replaced.
	m, _ := storeWith(t, ran)
	m.Now = func() time.Time { return now }
	m.Renew = func(context.Context, string) (Session, error) {
		return Session{AccessToken: "renewed", AccessExpires: now.Add(time.Hour), RefreshToken: "rotated"}, nil
	}
	code, _, _ := run(mover(m), movedLine(t, "petctl", "new"), "login", "receive")
	if s, _ := m.Load(); code != 5 || s.AccessToken != "renewed" || s.RefreshToken != "rotated" {
		t.Errorf("alive: exit = %d, stored = %+v", code, s)
	}
}

func TestMoveWithoutALoginIsNotLoggedIn(t *testing.T) {
	keyringEnv(t)
	m, _ := storeWith(t, Session{})
	code, stdout, stderr := run(mover(m), "", "login", "move")
	if code != 4 || stdout != "" || !strings.HasPrefix(stderr, "Error: not logged in\nHint: no login is stored in the system keyring to move.") {
		t.Errorf("exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	if err := m.Move(context.Background(), &bytes.Buffer{}, "petctl"); !errors.Is(err, ErrNotLoggedIn) {
		t.Errorf("Move: err = %v", err)
	}
}

// A run that renews while the login moves would hand the service a refresh
// token that is on its way to another machine. Move and Receive wait for
// the renew lock like a renewal does.
func TestMoveAndReceiveHoldTheRenewLock(t *testing.T) {
	m, store := storeWith(t, movable)
	before := store.Secret
	unlock, err := m.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var line bytes.Buffer
	if err := m.Move(ctx, &line, "petctl"); err == nil || line.Len() != 0 || store.Secret != before {
		t.Errorf("Move went ahead while the lock was held: err = %v, wrote %d bytes", err, line.Len())
	}
	to := &Manager{Store: &keystore.Memory{}, LockPath: m.LockPath}
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := to.Receive(ctx, []byte(movedLine(t, "petctl", "x")), "petctl", false); err == nil {
		t.Error("Receive went ahead while the lock was held")
	}

	unlock()
	if err := m.Move(context.Background(), &line, "petctl"); err != nil || store.Secret != "" {
		t.Errorf("after the lock was let go: err = %v", err)
	}
}

func TestABareTokenMovesAsItIs(t *testing.T) {
	m, store := storeWith(t, Session{})
	store.Secret = "a-bare-token-from-an-older-version"
	var line bytes.Buffer
	if err := m.Move(context.Background(), &line, "petctl"); err != nil {
		t.Fatal(err)
	}
	to, toStore := storeWith(t, Session{})
	if _, err := to.Receive(context.Background(), line.Bytes(), "petctl", false); err != nil || toStore.Secret != "a-bare-token-from-an-older-version" {
		t.Errorf("received %q, %v", toStore.Secret, err)
	}
}

// deleteFails is a store that cannot remove what it holds.
type deleteFails struct{ keystore.Memory }

func (d *deleteFails) Delete() error { return errors.New("the keyring is locked") }

func TestALoginThatWasSentButNotRemovedSaysToLogOut(t *testing.T) {
	store := &deleteFails{}
	m := &Manager{Store: store}
	if err := m.Save(movable); err != nil {
		t.Fatal(err)
	}
	err := m.Move(context.Background(), &bytes.Buffer{}, "petctl")
	var e *ctlkit.Error
	if !errors.As(err, &e) || !strings.Contains(e.Message, "removing it here failed") || !strings.Contains(e.Hint, `run "petctl logout" here at once`) {
		t.Errorf("err = %v", err)
	}
	noSecret(t, "the error", err.Error())
}
