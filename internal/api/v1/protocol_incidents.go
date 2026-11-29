// Copyright (c) 2026 Stellar Index contributors.
// SPDX-License-Identifier: Apache-2.0

package v1

import (
	"net/http"

	"github.com/Stellar-Index/StellarIndex/internal/canonical"
	"github.com/Stellar-Index/StellarIndex/internal/protocolincidents"
)

// registerProtocolListRoutes mounts the protocol directory and the protocol-incident records.
func (s *Server) registerProtocolListRoutes() {
	s.mux.HandleFunc("GET /v1/protocols", s.handleProtocolsList)
	s.mux.HandleFunc("GET /v1/protocol-incidents", s.handleProtocolIncidents)
	s.mux.HandleFunc("GET /v1/protocol-incidents/{id}", s.handleProtocolIncident)
}

// ProtocolIncidentSummary is one row of GET /v1/protocol-incidents.
type ProtocolIncidentSummary struct {
	ID              string                       `json:"id"`
	Revision        int                          `json:"revision"`
	Title           string                       `json:"title"`
	Date            string                       `json:"date"`
	Class           protocolincidents.Class      `json:"class"`
	Protocols       []string                     `json:"protocols"`
	Window          protocolincidents.Window     `json:"window"`
	Affected        []protocolincidents.Affected `json:"affected"`
	HeadlineFigures []protocolincidents.Figure   `json:"headline_figures"`
}

// ProtocolIncidentsList is the data block of GET /v1/protocol-incidents.
type ProtocolIncidentsList struct {
	Incidents []ProtocolIncidentSummary `json:"incidents"`
	Count     int                       `json:"count"`
}

// protocolIncidentRecords returns the records this deployment serves: they name mainnet contracts,
// so another network serves none. A record that fails validation is a 500, never a partial list.
func (s *Server) protocolIncidentRecords(w http.ResponseWriter, r *http.Request) ([]protocolincidents.Incident, bool) {
	if canonical.NetworkPassphrase() != canonical.PubnetPassphrase {
		return nil, true
	}
	all, err := protocolincidents.All()
	if err != nil {
		s.logger.Error("protocol incidents: embedded records invalid", "err", err)
		writeProblem(w, r, "https://api.stellarindex.io/errors/internal", "Internal error", http.StatusInternalServerError, "")
		return nil, false
	}
	return all, true
}

func (s *Server) handleProtocolIncidents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	protocol, contract := q.Get("protocol"), q.Get("contract")
	if protocol != "" {
		if _, ok := protocolByName(protocol); !ok {
			writeProblem(w, r, "https://api.stellarindex.io/errors/invalid-parameter",
				"Invalid parameter", http.StatusBadRequest,
				"protocol must be a protocol name from GET /v1/protocols")
			return
		}
	}
	if contract != "" && !canonical.IsContractID(contract) {
		writeProblem(w, r, "https://api.stellarindex.io/errors/invalid-contract-id",
			"Invalid contract id", http.StatusBadRequest,
			"contract must be a C… contract strkey")
		return
	}
	all, ok := s.protocolIncidentRecords(w, r)
	if !ok {
		return
	}
	rows := []ProtocolIncidentSummary{}
	for _, inc := range protocolincidents.Filter(all, protocol, contract) {
		rows = append(rows, ProtocolIncidentSummary{
			ID:              inc.ID,
			Revision:        inc.Revision,
			Title:           inc.Title,
			Date:            inc.Date,
			Class:           inc.Class,
			Protocols:       inc.Protocols,
			Window:          inc.Window,
			Affected:        inc.Affected,
			HeadlineFigures: inc.Headlines(),
		})
	}
	writeJSON(w, ProtocolIncidentsList{Incidents: rows, Count: len(rows)}, Flags{})
}

func (s *Server) handleProtocolIncident(w http.ResponseWriter, r *http.Request) {
	all, ok := s.protocolIncidentRecords(w, r)
	if !ok {
		return
	}
	inc, ok := protocolincidents.ByID(all, r.PathValue("id"))
	if !ok {
		writeProblem(w, r, "https://api.stellarindex.io/errors/not-found",
			"Protocol incident not found", http.StatusNotFound,
			"unknown incident id; GET /v1/protocol-incidents lists every record")
		return
	}
	writeJSON(w, inc, Flags{})
}
