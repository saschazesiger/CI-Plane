package store

import (
	"strings"
	"sync"
	"testing"
)

func TestNestedTransactionIsFound(t *testing.T) {
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.CheckNesting()
	// Side by side is fine, also one after a panic.
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = s.Tx(func(tx *Tx) error { return tx.Set("a", []byte("b")) })
		}()
	}
	wg.Wait()
	defer func() {
		if p, _ := recover().(string); !strings.Contains(p, "inside another one") {
			t.Fatalf("panic: %q", p)
		}
		if err := s.Tx(func(tx *Tx) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}()
	_ = s.Tx(func(*Tx) error { return s.View(func(*Tx) error { return nil }) })
	t.Fatal("not found")
}
