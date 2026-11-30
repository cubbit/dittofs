package example

import (
	"errors"
	"testing"
)

// TestCrashDropsUnsyncedBytes holds the wrapper's crash to its rule: the
// target's model allows an unsynced value to survive, so it could not tell a
// crash that drops nothing from one that works.
func TestCrashDropsUnsyncedBytes(t *testing.T) {
	cases := []struct {
		name  string
		write string
		off   int64
		want  string
	}{
		{name: "an append after the sync", write: "def", off: 3, want: "abc"},
		{name: "an overwrite of synced bytes", write: "xy", off: 1, want: "a"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fs := NewFS(t.TempDir())

			f, err := fs.Create("file")
			if err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				_ = f.Close()
			})

			if err := f.WriteAt([]byte("abc"), 0); err != nil {
				t.Fatal(err)
			}

			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}

			if err := f.WriteAt([]byte(c.write), c.off); err != nil {
				t.Fatal(err)
			}

			if err := fs.Crash(); err != nil {
				t.Fatal(err)
			}

			got, err := fs.ReadFile("file")
			if err != nil {
				t.Fatal(err)
			}

			if string(got) != c.want {
				t.Errorf("file after the crash is %q, want %q", got, c.want)
			}
		})
	}
}

// TestTornWriteWritesHalf holds the write fault to its rule: a log that read
// a short record back would see the torn half, so it must be on the file.
func TestTornWriteWritesHalf(t *testing.T) {
	fs := NewFS(t.TempDir())

	f, err := fs.Create("file")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = f.Close()
	})

	fs.Arm(PointWrite)

	if err := f.WriteAt([]byte("abcd"), 0); !errors.Is(err, ErrInjected) {
		t.Fatalf("torn write returned %v, want %v", err, ErrInjected)
	}

	got, err := fs.ReadFile("file")
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "ab" {
		t.Errorf("file after the torn write is %q, want %q", got, "ab")
	}
}
