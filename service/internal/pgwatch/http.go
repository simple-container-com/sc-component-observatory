// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package pgwatch

import (
	"encoding/json"
	"net/http"
	"time"
)

// Handler serves GET /api/v1/databases: the last sweep. Mount it behind auth.
func (w *Watcher) Handler() http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		dbs, at, errMsg := w.Databases()
		if dbs == nil {
			dbs = []Database{}
		}
		doc := struct {
			Databases []Database `json:"databases"`
			SweptAt   *time.Time `json:"sweptAt,omitempty"`
			Error     string     `json:"error,omitempty"`
		}{Databases: dbs, Error: errMsg}
		if !at.IsZero() {
			doc.SweptAt = &at
		}
		rw.Header().Set("Content-Type", "application/json")
		rw.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(rw).Encode(doc)
	})
}
