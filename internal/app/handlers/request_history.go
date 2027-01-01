package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/thushan/olla/internal/adapter/history"
	"github.com/thushan/olla/internal/core/constants"
	"github.com/thushan/olla/internal/core/domain"
)

const historyPath = "/internal/stats/history"

// SetHistory wires in what groups of requests took over the last months.
func (a *Application) SetHistory(h *history.History) { a.history = h }

// historyHandler is for whoever runs this Olla. It names all clients and hosts, so that a
// client is refused, and another Olla too, even where no keys are in use.
func (a *Application) historyHandler(w http.ResponseWriter, r *http.Request) {
	if client := domain.ClientFrom(r.Context()); client != nil || domain.IsViaOlla(r.Context()) {
		name := ""
		if client != nil {
			name = client.Name
		}
		a.rejectClient(w, r, historyPath, name, http.StatusForbidden, "the history of requests is only for whoever runs this Olla")
		return
	}
	if a.history == nil {
		http.Error(w, "no history is kept", http.StatusNotFound)
		return
	}
	query, err := historyQuery(r)
	var answer *history.Answer
	if err == nil {
		answer, err = a.history.Ask(query)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set(constants.HeaderContentType, constants.ContentTypeJSON)
	w.Header().Set("Cache-Control", "no-store")
	if err = json.NewEncoder(w).Encode(answer); err != nil {
		a.logger.Error("Failed to encode history response", "error", err)
	}
}

// historyQuery reads ?from=, ?step=, ?by=task,host and a value for each name that has to match.
func historyQuery(r *http.Request) (query history.Query, err error) {
	values := r.URL.Query()
	if from := values.Get("from"); from != "" {
		if query.From, err = time.Parse(time.RFC3339, from); err != nil {
			return query, errors.New("from must be a time such as 2027-01-31T08:00:00Z")
		}
	}
	if step := values.Get("step"); step != "" {
		if query.Step, err = time.ParseDuration(step); err != nil {
			return query, errors.New("step must be a duration such as 3h")
		}
	}
	if by := values.Get("by"); by != "" {
		query.By = strings.Split(by, ",")
	}
	query.Where = make(map[string]string)
	for name := range values {
		switch {
		case slices.Contains(history.Names, name):
			query.Where[name] = values.Get(name)
		case name != "from" && name != "step" && name != "by":
			return query, fmt.Errorf("unknown parameter, there are from, step, by, %s", strings.Join(history.Names, ", "))
		}
	}
	return query, nil
}
