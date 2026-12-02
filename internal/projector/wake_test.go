package projector

import "testing"

// Wake leaves exactly one pending signal per source and never blocks, however often it is called.
func TestProjector_WakeSignalsEverySourceOnce(t *testing.T) {
	p := New(nil, Registry{Sources: []Source{{Name: "a"}, {Name: "b"}}}, nil, nil)
	p.Wake()
	p.Wake()
	for _, name := range []string{"a", "b"} {
		select {
		case <-p.wake[name]:
		default:
			t.Fatalf("source %s was not woken", name)
		}
		select {
		case <-p.wake[name]:
			t.Fatalf("source %s holds more than one pending wake", name)
		default:
		}
	}
}
