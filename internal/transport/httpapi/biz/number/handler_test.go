package number

import (
	"log/slog"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"

	"github.com/wnnce/sipstage/internal/engine"
	"github.com/wnnce/sipstage/internal/transport/httpapi/base"
	"github.com/wnnce/sipstage/internal/transport/httpapi/internal/apitest"
	"github.com/wnnce/sipstage/pkg/api"
	"github.com/wnnce/sipstage/pkg/sipstage"
)

type fakeReservations struct{}

func (fakeReservations) Reservations(owner string) []engine.NumberInfo {
	return []engine.NumberInfo{{Reservation: sipstage.Reservation{Number: "9" + owner}, SessionID: "s_1"}}
}

func TestListIsScopedToTheOwner(t *testing.T) {
	h := NewHandler(base.New(slog.New(slog.DiscardHandler)), fakeReservations{})
	router := apitest.Router("probe", func(r chi.Router) { Route(r, h) })
	status, body := apitest.Do(t, router, http.MethodGet, "/numbers", nil)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, api.NumberList{Numbers: []api.Number{{Number: "9probe", SessionID: "s_1"}}},
		apitest.Decode[api.NumberList](t, body))
}
