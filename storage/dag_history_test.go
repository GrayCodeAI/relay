package storage

import (
	"path/filepath"
	"testing"
)

func TestDAGReopenPreservesAncestry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "history.db")
	dag, err := NewDAG(path, "project")
	if err != nil {
		t.Fatal(err)
	}
	parent := ""
	for _, body := range []string{"a", "b", "c"} {
		n, err := dag.Append(ctx, parent, "user", body)
		if err != nil {
			t.Fatal(err)
		}
		parent = n.ID
	}
	if err := dag.Close(); err != nil {
		t.Fatal(err)
	}

	for _, op := range []string{"append", "fork"} {
		t.Run(op, func(t *testing.T) {
			d, err := NewDAG(path, "project")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = d.Close() }()
			var n *DAGNode
			want := "abcd"
			if op == "append" {
				n, err = d.Append(ctx, parent, "assistant", "d")
			} else {
				n, err = d.Fork(ctx, parent)
				want = "abc"
			}
			if err != nil {
				t.Fatal(err)
			}
			history, err := d.History(ctx, n.ID)
			if err != nil {
				t.Fatal(err)
			}
			var got string
			for _, step := range history {
				got += step.Content
			}
			if got != want {
				t.Errorf("history = %q, want %q", got, want)
			}
			child, err := d.store.GetNode(ctx, n.ID)
			if err != nil {
				t.Fatal(err)
			}
			base, err := d.store.GetNode(ctx, n.ParentID)
			if err != nil {
				t.Fatal(err)
			}
			if child.Sequence <= base.Sequence {
				t.Errorf("child sequence %d, parent %d", child.Sequence, base.Sequence)
			}
		})
	}
}

func TestOldSequenceResetsDoNotReorderHistory(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := t.Context()
	for _, n := range []*Node{
		{ID: "a", Sequence: 1, NodeType: NodeTypeUser},
		{ID: "b", ParentID: "a", Sequence: 2, NodeType: NodeTypeAssistant},
		{ID: "c", ParentID: "b", Sequence: 1, NodeType: NodeTypeUser},
	} {
		if err := s.CreateNode(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	ancestors, err := s.GetAncestors(ctx, "c")
	if err != nil {
		t.Fatal(err)
	}
	subtree, err := s.GetSubtree(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	for name, nodes := range map[string][]*Node{"ancestors": ancestors, "subtree": subtree} {
		var ids string
		for _, n := range nodes {
			ids += n.ID
		}
		if ids != "abc" {
			t.Errorf("%s = %q, want abc", name, ids)
		}
	}
}

func TestDAGPruneMovesHeadOnlyOnSuccess(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	d := NewDAGFromStore(s, "project")
	ctx := t.Context()
	root, err := d.Append(ctx, "", "user", "root")
	if err != nil {
		t.Fatal(err)
	}
	child, err := d.Append(ctx, root.ID, "assistant", "reply")
	if err != nil {
		t.Fatal(err)
	}
	tip, err := d.Append(ctx, child.ID, "user", "follow-up")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER interrupt BEFORE DELETE ON nodes BEGIN SELECT RAISE(ABORT,'busy'); END`); err != nil {
		t.Fatal(err)
	}
	if err := d.Prune(ctx, child.ID); err == nil {
		t.Fatal("expected deletion failure")
	}
	if got, err := d.Head(ctx); err != nil || got.ID != tip.ID {
		t.Errorf("head after failed delete = %+v, %v", got, err)
	}
	if _, err := s.db.ExecContext(ctx, "DROP TRIGGER interrupt"); err != nil {
		t.Fatal(err)
	}
	if err := d.Prune(ctx, child.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := d.Head(ctx); err != nil || got.ID != root.ID {
		t.Errorf("head after pruning active branch = %+v, %v", got, err)
	}
	if err := d.Prune(ctx, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Head(ctx); err == nil {
		t.Error("pruning the root retained a head")
	}
}
