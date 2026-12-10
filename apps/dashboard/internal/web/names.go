package web

import (
	"context"
	"log/slog"
	"net/http"
)

// maxNameReads is the most sub-accounts one page render reads by id for the names of its transfers; a transfer to one
// beyond that keeps the plain wording.
const maxNameReads = 10

// subaccountNames maps sub-account ids to names for the transfers among posts, which are the ones the page shows. known
// are sub-accounts the page has already read; each other id is read once with GET /v1/sub-accounts/{id}, at most
// maxNameReads of them. A read that fails leaves its transfers with the plain wording.
func (s *server) subaccountNames(ctx context.Context, bearer string, posts []posting, known ...subaccount) map[string]string {
	names := make(map[string]string, len(known))
	for _, a := range known {
		names[a.ID] = a.Name
	}
	reads := 0
	for _, p := range posts {
		if _, ok := names[p.SubaccountID]; ok || p.SubaccountID == "" || (p.Type != "subaccount_allocate" && p.Type != "subaccount_return") {
			continue
		}
		if reads == maxNameReads {
			break
		}
		reads++
		a, err := s.api.subaccount(ctx, bearer, p.SubaccountID)
		if err != nil && !isStatus(err, http.StatusNotFound) {
			slog.Warn("dashboard: sub-account name failed", "err", err)
		}
		names[p.SubaccountID] = a.Name // empty when the read failed, so the id is asked once
	}
	return names
}
