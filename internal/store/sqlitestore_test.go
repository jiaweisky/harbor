package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv/taskstore"

	"github.com/jiaweisky/harbor/internal/store"
)

// TestSQLiteStoreSurvivesReopen verifies a persisted task is reloaded when the
// store is reopened.
func TestSQLiteStoreSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.db")
	ctx := context.Background()

	s, err := store.NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer s.Close()
	task := &a2a.Task{ID: "t1", ContextID: "c1", Status: a2a.TaskStatus{State: a2a.TaskStateWorking}}
	if _, err := s.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}

	reopened, err := store.NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.Get(ctx, "t1")
	if err != nil {
		t.Fatalf("Get after reopen: %v", err)
	}
	if got.Task.ID != "t1" || got.Task.ContextID != "c1" {
		t.Fatalf("got %+v", got.Task)
	}
}

// TestReconcileInterruptedFailsWorkingTasks verifies a task left working by a
// restart is failed, while terminal tasks are left alone: a working task has no
// runner after a restart, so nothing could ever move it again.
func TestReconcileInterruptedFailsWorkingTasks(t *testing.T) {
	ctx := context.Background()
	s, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer s.Close()

	for _, id := range []a2a.TaskID{"working", "done", "canceled"} {
		state := a2a.TaskStateWorking
		switch id {
		case "done":
			state = a2a.TaskStateCompleted
		case "canceled":
			state = a2a.TaskStateCanceled
		}

		if _, err := s.Create(ctx, &a2a.Task{ID: id, ContextID: "c1", Status: a2a.TaskStatus{State: state}}); err != nil {
			t.Fatalf("Create %s: %v", id, err)
		}
	}

	n, err := s.ReconcileInterrupted(ctx, "interrupted by restart")
	if err != nil {
		t.Fatalf("ReconcileInterrupted: %v", err)
	}

	if n != 1 {
		t.Fatalf("reconciled %d tasks, want 1 (only the working one)", n)
	}

	working, err := s.Get(ctx, "working")
	if err != nil {
		t.Fatalf("Get working: %v", err)
	}

	if working.Task.Status.State != a2a.TaskStateFailed {
		t.Fatalf("state = %q, want failed", working.Task.Status.State)
	}

	if working.Task.Status.Message == nil ||
		working.Task.Status.Message.Metadata["harbor.errorCode"] != "interrupted" {
		t.Fatalf("status message = %+v, want an interrupted error code", working.Task.Status.Message)
	}

	for _, id := range []a2a.TaskID{"done", "canceled"} {
		got, err := s.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get %s: %v", id, err)
		}

		if got.Task.Status.State == a2a.TaskStateFailed {
			t.Fatalf("task %s was a terminal state and must not be rewritten", id)
		}
	}

	// Idempotent: a second pass has nothing left to fail.
	if n, err := s.ReconcileInterrupted(ctx, "again"); err != nil || n != 0 {
		t.Fatalf("second pass = (%d, %v), want (0, nil)", n, err)
	}
}

// TestSQLiteStoreVersions verifies create/update versioning and the rejected
// upgrade when the previous version does not match.
func TestSQLiteStoreVersions(t *testing.T) {
	ctx := context.Background()
	s, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	task := &a2a.Task{ID: "t1", ContextID: "c1", Status: a2a.TaskStatus{State: a2a.TaskStateSubmitted}}
	v, err := s.Create(ctx, task)
	if err != nil || v != taskstore.TaskVersion(1) {
		t.Fatalf("Create = %v, %v; want version 1", v, err)
	}
	if _, err := s.Create(ctx, task); !errors.Is(err, taskstore.ErrTaskAlreadyExists) {
		t.Fatalf("duplicate Create err = %v, want ErrTaskAlreadyExists", err)
	}

	task.Status.State = a2a.TaskStateWorking
	if v2, err := s.Update(ctx, &taskstore.UpdateRequest{Task: task, PrevVersion: v}); err != nil || v2 != 2 {
		t.Fatalf("Update = %v, %v; want version 2", v2, err)
	}

	// A stale expected version must be rejected.
	req := &taskstore.UpdateRequest{Task: task, PrevVersion: 1}
	if _, err := s.Update(ctx, req); !errors.Is(err, taskstore.ErrConcurrentModification) {
		t.Fatalf("stale Update err = %v, want ErrConcurrentModification", err)
	}

	got, err := s.Get(ctx, "t1")
	if err != nil || got.Version != 2 || got.Task.Status.State != a2a.TaskStateWorking {
		t.Fatalf("Get = %+v, %v", got, err)
	}
}

// TestSQLiteStoreListRequiresUser verifies List rejects an unauthenticated
// caller (the default authenticator has no identity).
func TestSQLiteStoreListRequiresUser(t *testing.T) {
	s, err := store.NewSQLiteStore(filepath.Join(t.TempDir(), "tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.List(context.Background(), &a2a.ListTasksRequest{}); !errors.Is(err, a2a.ErrUnauthenticated) {
		t.Fatalf("List err = %v, want ErrUnauthenticated", err)
	}
}
