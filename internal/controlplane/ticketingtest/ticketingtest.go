// Package ticketingtest is the contract every ticketing adapter meets. Each
// adapter's tests run it against a fake of that adapter's ticketing system.
package ticketingtest

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/itsankoff/incident-copilot/internal/controlplane"
)

// Ticket is what a human sees in the ticketing system.
type Ticket struct {
	Title, Body string
	Comments    []string
}

// Backend is one adapter and the system behind it.
type Backend struct {
	Tickets controlplane.Ticketing
	// Read is ticket ref as the ticketing system holds it.
	Read func(ref string) Ticket
	// HumanCloses are the ways a human ends a ticket, by the reason State
	// gives for each. Empty when only incident-copilot can close one.
	HumanCloses map[string]func(ref string)
	// Unknown is a well-formed reference to no ticket.
	Unknown string
}

// Run checks the contract; open starts a Backend with no tickets.
func Run(t *testing.T, open func(t *testing.T) Backend) {
	ctx := context.Background()
	create := func(t *testing.T, b Backend, title, body string) string {
		t.Helper()
		ref, err := b.Tickets.Create(ctx, title, body)
		if err != nil {
			t.Fatal(err)
		}
		if ref == "" {
			t.Fatal("Create returned no reference")
		}
		return ref
	}
	wantState := func(t *testing.T, b Backend, ref string, closed bool) string {
		t.Helper()
		got, reason, err := b.Tickets.State(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		if got != closed || (reason != "") != closed {
			t.Fatalf("State(%s) = %v, %q, want closed %v, with a reason only when closed", ref, got, reason, closed)
		}
		return reason
	}

	t.Run("open, comment, and retitle", func(t *testing.T) {
		b := open(t)
		ref := create(t, b, "[critical] A on prod/demo/Deployment/orders", "**Target:** `orders`\n\nbody")
		other := create(t, b, "B on prod/demo/Deployment/inventory", "other")
		if ref == other {
			t.Fatalf("two tickets share the reference %q", ref)
		}
		wantState(t, b, ref, false)
		for _, c := range []string{"## Root-cause analysis\n\n**Confidence:** high", "Signal joined: `B`"} {
			if err := b.Tickets.Comment(ctx, ref, c); err != nil {
				t.Fatal(err)
			}
		}
		if err := b.Tickets.SetTitle(ctx, ref, "A on prod/demo/Deployment/orders"); err != nil {
			t.Fatal(err)
		}
		got := b.Read(ref)
		if got.Title != "A on prod/demo/Deployment/orders" || got.Body != "**Target:** `orders`\n\nbody" {
			t.Errorf("ticket %+v", got)
		}
		if want := []string{"## Root-cause analysis\n\n**Confidence:** high", "Signal joined: `B`"}; !slices.Equal(got.Comments, want) {
			t.Errorf("comments %q, want %q", got.Comments, want)
		}
		if o := b.Read(other); o.Title != "B on prod/demo/Deployment/inventory" || len(o.Comments) != 0 {
			t.Errorf("the other ticket changed: %+v", o)
		}
		wantState(t, b, ref, false)
	})

	t.Run("incident-copilot closes", func(t *testing.T) {
		b := open(t)
		ref, other := create(t, b, "A", "body"), create(t, b, "B", "body")
		if err := b.Tickets.Comment(ctx, ref, "**Closing**"); err != nil {
			t.Fatal(err)
		}
		if err := b.Tickets.Close(ctx, ref); err != nil {
			t.Fatal(err)
		}
		wantState(t, b, ref, true)
		wantState(t, b, other, false)
		if c := b.Read(ref).Comments; !slices.Equal(c, []string{"**Closing**"}) {
			t.Errorf("comments %q, want the closing one", c)
		}
	})

	t.Run("a human closes", func(t *testing.T) {
		b := open(t)
		for want, end := range b.HumanCloses {
			ref := create(t, b, "A", "body")
			end(ref)
			if got := wantState(t, b, ref, true); got != want {
				t.Errorf("reason %q, want %q", got, want)
			}
		}
	})

	t.Run("a mention names the ticket", func(t *testing.T) {
		b := open(t)
		ref := create(t, b, "A", "body")
		if m := b.Tickets.Mention(ref); !strings.Contains(m, ref) {
			t.Errorf("Mention(%q) = %q", ref, m)
		}
	})

	t.Run("an unknown ticket is an error", func(t *testing.T) {
		b := open(t)
		create(t, b, "A", "body")
		_, _, stateErr := b.Tickets.State(ctx, b.Unknown)
		for op, err := range map[string]error{
			"State":    stateErr,
			"Comment":  b.Tickets.Comment(ctx, b.Unknown, "x"),
			"SetTitle": b.Tickets.SetTitle(ctx, b.Unknown, "x"),
			"Close":    b.Tickets.Close(ctx, b.Unknown),
		} {
			if err == nil {
				t.Errorf("%s of an unknown ticket succeeded", op)
			}
		}
	})
}
