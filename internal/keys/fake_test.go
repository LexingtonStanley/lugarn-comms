package keys

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The fake lugarn-keys is this test binary, copied into a directory of its own
// as lugarn-keys (lugarn-keys.exe on Windows) so it runs on every CI OS. When
// LUGARN_KEYS_FAKE is set it plays the verb instead of running the tests:
//
//	LUGARN_KEYS_FAKE      the behaviour (see fake)
//	LUGARN_KEYS_FAKE_DIR  where it records argv.json and stdin, and reads the
//	                      stdout, stderr and exit files a test prepared
//	LUGARN_KEYS_FAKE_LINES, LUGARN_KEYS_FAKE_LEN  for "lines": how many lines of how many 'A's
//
// "wait" plays `lugarn-keys phone wait` from a script file (see fakeWait).
const fakeEnv = "LUGARN_KEYS_FAKE"

var fakeDir string

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeEnv); mode != "" {
		os.Exit(fake(mode))
	}
	dir, err := os.MkdirTemp("", "lugarn-keys-fake-")
	if err == nil {
		err = copyExecutable(filepath.Join(dir, fakeName()))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fakeDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func fakeName() string {
	if runtime.GOOS == "windows" {
		return Binary + ".exe"
	}
	return Binary
}

func copyExecutable(to string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	return os.WriteFile(to, data, 0o700)
}

func fake(mode string) int {
	dir := os.Getenv("LUGARN_KEYS_FAKE_DIR")
	record := func() {
		argv, _ := json.Marshal(os.Args)
		_ = os.WriteFile(filepath.Join(dir, "argv.json"), argv, 0o600)
		// ReadAll returns only at EOF: a relay that left stdin open would hang here.
		in, _ := io.ReadAll(os.Stdin)
		_ = os.WriteFile(filepath.Join(dir, "stdin"), in, 0o600)
	}
	emit := func() int {
		if b, err := os.ReadFile(filepath.Join(dir, "stdout")); err == nil {
			_, _ = os.Stdout.Write(b)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "stderr")); err == nil {
			_, _ = os.Stderr.Write(b)
		}
		code := 0
		if b, err := os.ReadFile(filepath.Join(dir, "exit")); err == nil {
			code, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		return code
	}
	switch mode {
	case "script":
		record()
		return emit()
	case "no-read":
		// Answers without reading stdin at all.
		return emit()
	case "lines":
		record()
		n, _ := strconv.Atoi(os.Getenv("LUGARN_KEYS_FAKE_LINES"))
		size, _ := strconv.Atoi(os.Getenv("LUGARN_KEYS_FAKE_LEN"))
		w := bufio.NewWriterSize(os.Stdout, 1<<16)
		line := strings.Repeat("A", size) + "\n"
		for i := 0; i < n; i++ {
			_, _ = w.WriteString(line)
		}
		_ = w.Flush()
		return 0
	case "flood-lines", "flood-bytes":
		record()
		chunk := strings.Repeat("QQ\n", 1024)
		if mode == "flood-bytes" {
			chunk = strings.Repeat("A", 3072)
		}
		start := time.Now()
		for time.Since(start) < time.Minute {
			if _, err := io.WriteString(os.Stdout, chunk); err != nil {
				return 0
			}
		}
		return 0
	case "hang":
		record()
		time.Sleep(time.Hour)
		return 0
	case "hang-child":
		// A child in the verb's process group holds stdout open and outlives it.
		record()
		child := exec.Command(os.Args[0])
		child.Path, _ = os.Executable()
		child.Env = append(os.Environ(), fakeEnv+"=sleep")
		child.Stdout = os.Stdout
		if child.Start() == nil {
			_ = os.WriteFile(filepath.Join(dir, "child.pid"), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		time.Sleep(time.Hour)
		return 0
	case "wait":
		return fakeWait(dir)
	case "sleep":
		time.Sleep(time.Hour)
		return 0
	case "late-writer":
		// Writes to the verb's stdout after the verb has exited.
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(os.Stdout, "QQ\nQQ\n")
		return 0
	case "exit-then-write":
		record()
		child := exec.Command(os.Args[0])
		child.Path, _ = os.Executable()
		child.Env = append(os.Environ(), fakeEnv+"=late-writer")
		child.Stdout = os.Stdout
		_ = child.Start()
		return emit()
	case "signal":
		record()
		killSelf()
		time.Sleep(time.Hour)
		return 0
	}
	fmt.Fprintln(os.Stderr, "unknown fake mode")
	return 99
}

// fakeWait runs the steps in dir/script, one a line, recording argv first.
// Like the real verb it reads stdin throughout, appending what arrives to
// dir/life.<pid>, and exits 0 at stdin's EOF unless the script said
// ignore-eof. Steps:
//
//	out <go-quoted>       one write to stdout
//	repeat <n> <quoted>   one write of the text n times
//	err <go-quoted>       one write to stderr
//	sleep <ms>
//	await <name>          until dir/<name> exists
//	mark <name>           create dir/<name>
//	child                 start a child in the verb's process group that
//	                      outlives it, its pid in dir/child.<pid> (POSIX only)
//	flood                 write "beat\n" until stdout fails
//	hold                  sleep for an hour
//	signal                die by a signal
//	exit <code>
//	ignore-eof
//	await-eof             until stdin's EOF (after ignore-eof)
func fakeWait(dir string) int {
	argv, _ := json.Marshal(os.Args)
	_ = os.WriteFile(filepath.Join(dir, "argv.json"), argv, 0o600)
	pid := strconv.Itoa(os.Getpid())
	_ = os.WriteFile(filepath.Join(dir, "verb."+pid), nil, 0o600)
	script, _ := os.ReadFile(filepath.Join(dir, "script"))
	var ignoreEOF atomic.Bool
	eof := make(chan struct{})
	go func() {
		life, _ := os.OpenFile(filepath.Join(dir, "life."+pid), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			_, _ = life.Write(buf[:n])
			if err != nil {
				if !ignoreEOF.Load() {
					os.Exit(0)
				}
				close(eof)
				return
			}
		}
	}()
	for _, step := range strings.Split(string(script), "\n") {
		word, rest, _ := strings.Cut(step, " ")
		switch word {
		case "out", "err":
			text, _ := strconv.Unquote(rest)
			w := os.Stdout
			if word == "err" {
				w = os.Stderr
			}
			_, _ = w.WriteString(text)
		case "repeat":
			count, quoted, _ := strings.Cut(rest, " ")
			n, _ := strconv.Atoi(count)
			text, _ := strconv.Unquote(quoted)
			_, _ = os.Stdout.WriteString(strings.Repeat(text, n))
		case "sleep":
			ms, _ := strconv.Atoi(rest)
			time.Sleep(time.Duration(ms) * time.Millisecond)
		case "await":
			for {
				if _, err := os.Stat(filepath.Join(dir, rest)); err == nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
		case "mark":
			_ = os.WriteFile(filepath.Join(dir, rest), nil, 0o600)
		case "child":
			if runtime.GOOS == "windows" {
				// Nothing kills a group there; don't leave a sleeper behind.
				continue
			}
			child := exec.Command(os.Args[0])
			child.Path, _ = os.Executable()
			child.Env = append(os.Environ(), fakeEnv+"=sleep")
			if child.Start() == nil {
				_ = os.WriteFile(filepath.Join(dir, "child."+strconv.Itoa(child.Process.Pid)), nil, 0o600)
			}
		case "flood":
			for {
				if _, err := os.Stdout.WriteString("beat\n"); err != nil {
					return 0
				}
			}
		case "hold":
			time.Sleep(time.Hour)
		case "signal":
			killSelf()
		case "exit":
			code, _ := strconv.Atoi(rest)
			return code
		case "await-eof":
			<-eof
		case "ignore-eof":
			ignoreEOF.Store(true)
		}
	}
	return 0
}
