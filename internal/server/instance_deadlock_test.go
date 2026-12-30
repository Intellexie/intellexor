package server

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Intellexie/intellexor/internal/alarm"
	"github.com/Intellexie/intellexor/internal/session"
	"github.com/Intellexie/intellexor/internal/store"
)

// A lazy instance creation must not deadlock with an alarm broadcast. The
// former takes the server lock before app registration; the latter takes the
// app registry lock before publishing through the server mirror.
func TestInstanceCreationDoesNotDeadlockWithAlarmBroadcast(t *testing.T) {
	t.Setenv("INTELLEXOR_DATA", t.TempDir())
	store.ResetDataDirForTest()
	root := t.TempDir()
	s := New(root, "test")
	in := s.Instance(root)
	sess := &session.Session{ProjectID: store.ProjectID(root), Directory: root}
	if err := in.Mgr.Create(sess); err != nil {
		t.Fatal(err)
	}
	if _, err := alarm.Add(store.ProjectID(root), sess.ID, time.Now().Unix()+60, ""); err != nil {
		t.Fatal(err)
	}

	const workers = 8
	start := make(chan struct{})
	errs := make(chan error, workers*2)
	var wg sync.WaitGroup
	for n := 0; n < workers; n++ {
		wg.Add(2)
		go func(n int) {
			defer wg.Done()
			<-start
			dir := filepath.Join(root, fmt.Sprintf("new-%d", n))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				errs <- err
				return
			}
			s.Instance(dir)
		}(n)
		go func() {
			defer wg.Done()
			<-start
			in.PublishAlarmUpdate()
		}()
	}
	close(start)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("instance creation and alarm broadcast deadlocked")
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
