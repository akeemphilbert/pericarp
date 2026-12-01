package domain_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/akeemphilbert/pericarp/pkg/eventsourcing/domain"
)

var (
	errProjectionWrite = errors.New("projection write failed")
	errGraphWrite      = errors.New("graph write failed")
)

// rowError is a handler error type a caller might branch on with errors.As.
type rowError struct{ table string }

func (e *rowError) Error() string { return "row error in " + e.table }

// TestDispatch_HandlerErrorsAreUnwrappable pins that Dispatch's error wraps
// every failing handler's error, so errors.Is and errors.As see each of them,
// and that its message still names each one.
func TestDispatch_HandlerErrorsAreUnwrappable(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		handlerErrs []error
		wantIs      []error
		wantAs      bool
	}{
		{
			name:        "one failing handler",
			handlerErrs: []error{errProjectionWrite},
			wantIs:      []error{errProjectionWrite},
		},
		{
			name:        "two failing handlers with different errors",
			handlerErrs: []error{errProjectionWrite, errGraphWrite},
			wantIs:      []error{errProjectionWrite, errGraphWrite},
		},
		{
			name:        "a failing handler wraps its cause",
			handlerErrs: []error{errors.Join(errors.New("upsert resources"), errProjectionWrite)},
			wantIs:      []error{errProjectionWrite},
		},
		{
			name:        "a typed handler error",
			handlerErrs: []error{&rowError{table: "resources"}, errGraphWrite},
			wantIs:      []error{errGraphWrite},
			wantAs:      true,
		},
		{
			name:        "one handler fails and one succeeds",
			handlerErrs: []error{errProjectionWrite, nil},
			wantIs:      []error{errProjectionWrite},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			d := domain.NewEventDispatcher()
			for _, herr := range tt.handlerErrs {
				if err := d.SubscribeWildcard(func(context.Context, domain.EventEnvelope[any]) error {
					return herr
				}); err != nil {
					t.Fatalf("Failed to subscribe: %v", err)
				}
			}

			envelope := domain.EventEnvelope[any]{ID: "evt-1", AggregateID: "user-1", EventType: "user.created", SequenceNo: 1}
			err := d.Dispatch(context.Background(), envelope)
			if err == nil {
				t.Fatal("Expected an error from the failing handlers")
			}

			for _, want := range tt.wantIs {
				if !errors.Is(err, want) {
					t.Errorf("errors.Is(err, %q) = false; err = %v", want, err)
				}
			}
			var re *rowError
			if got := errors.As(err, &re); got != tt.wantAs {
				t.Errorf("errors.As(err, *rowError) = %v, want %v; err = %v", got, tt.wantAs, err)
			}

			msg := err.Error()
			if !strings.HasPrefix(msg, "dispatch errors: ") {
				t.Errorf("Expected the message to start with %q, got %q", "dispatch errors: ", msg)
			}
			for _, herr := range tt.handlerErrs {
				if herr == nil {
					continue
				}
				if !strings.Contains(msg, herr.Error()) {
					t.Errorf("Expected the message to name handler error %q, got %q", herr, msg)
				}
			}
			if !strings.Contains(msg, `event type "user.created"`) {
				t.Errorf("Expected the message to name the event type, got %q", msg)
			}
		})
	}
}
