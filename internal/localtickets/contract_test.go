package localtickets

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/itsankoff/incident-copilot/internal/controlplane/ticketingtest"
)

func TestTicketingContract(t *testing.T) {
	ticketingtest.Run(t, func(t *testing.T) ticketingtest.Backend {
		tk := open(t, filepath.Join(t.TempDir(), "tickets.db"))
		return ticketingtest.Backend{
			Tickets: tk,
			Read: func(ref string) ticketingtest.Ticket {
				got, err := tk.ticket(context.Background(), ref)
				if err != nil {
					t.Fatal(err)
				}
				out := ticketingtest.Ticket{Title: got.Title, Body: got.Body}
				for _, c := range got.Comments {
					out.Comments = append(out.Comments, c.Body)
				}
				return out
			},
			Unknown: "99", // and no HumanCloses: the page is read-only
		}
	})
}
