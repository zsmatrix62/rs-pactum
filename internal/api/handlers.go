package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"strconv"
	"strings"

	"github.com/zsmatrix62/rs-pactum/internal/account"
	"github.com/zsmatrix62/rs-pactum/internal/contract"
	"github.com/zsmatrix62/rs-pactum/internal/engine"
	"github.com/zsmatrix62/rs-pactum/internal/store"
)

func panicType(v any) string { return fmt.Sprintf("%T", v) }

func stackTrace() string {
	buf := make([]byte, 4096)
	n := runtime.Stack(buf, false)
	return string(buf[:n])
}

func rejectUnknownQuery(r *http.Request, allowed ...string) error {
	set := make(map[string]bool, len(allowed))
	for _, k := range allowed {
		set[k] = true
	}
	for k := range r.URL.Query() {
		if !set[k] {
			return contract.FieldErrorf("query."+k, "unknown parameter")
		}
	}
	return nil
}

func parseLimit(r *http.Request, def, max int) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 || n > max {
		return 0, contract.FieldErrorf("query.limit", fmt.Sprintf("must be an integer in 1..%d", max))
	}
	return n, nil
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request, name string) {
	if name == "healthz" {
		writeJSON(w, http.StatusOK, struct {
			Status string `json:"status"`
		}{Status: "ok"})
		return
	}
	if s.engine != nil && s.engine.Ready() && s.dbOK.Load() {
		writeJSON(w, http.StatusOK, struct {
			Status string `json:"status"`
		}{Status: "ready"})
		return
	}
	writeJSON(w, http.StatusServiceUnavailable, struct {
		Status string `json:"status"`
	}{Status: "not_ready"})
}

func (s *Server) handleCreateAccount(w http.ResponseWriter, r *http.Request) error {
	body, err := readBody(r)
	if err != nil {
		return err
	}
	req, err := parseAccountCreate(body)
	if err != nil {
		return err
	}
	now := s.clk.Now().UTC()
	row, created, err := s.acct.CreateOrReopen(r.Context(), callerIDFrom(r), req.BrokerType, req.ClientAccountID, req.Credential, now)
	if err != nil {
		return err
	}
	if s.engine != nil {
		if rerr := s.engine.AccountReady(r.Context(), row.AccountKey); rerr != nil {
			s.log.Warn("account ready reconciliation failed", "account_key", row.AccountKey, "error", rerr)
		}
	}
	status := s.acct.State(row.AccountKey)
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	writeJSON(w, code, toAccountDTO(row, status))
	return nil
}

func (s *Server) handleGetAccount(w http.ResponseWriter, r *http.Request, key string) error {
	caller := callerIDFrom(r)
	row, err := s.acct.GetAccountRow(r.Context(), caller, contract.AccountKey(key))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return newAPIError(http.StatusNotFound, "NOT_FOUND", "not found")
		}
		return err
	}
	writeJSON(w, http.StatusOK, toAccountDTO(row, s.acct.State(row.AccountKey)))
	return nil
}

func (s *Server) handleCreateContract(w http.ResponseWriter, r *http.Request) error {
	body, err := readBody(r)
	if err != nil {
		return err
	}
	spec, err := contract.ParseCreateContract(body)
	if err != nil {
		return err
	}
	res, err := s.engine.CreateContract(r.Context(), callerIDFrom(r), spec)
	if err != nil {
		return err
	}
	code := http.StatusOK
	if res.Created {
		code = http.StatusCreated
	}
	writeJSON(w, code, toContractDTO(res.Contract))
	return nil
}

func (s *Server) handleListContracts(w http.ResponseWriter, r *http.Request) error {
	if err := rejectUnknownQuery(r, "status", "client_contract_id", "account_key", "symbol", "limit", "cursor"); err != nil {
		return err
	}
	q := r.URL.Query()
	var f store.ContractFilter
	if v := q.Get("status"); v != "" {
		st := contract.ContractStatus(v)
		if !st.Valid() {
			return contract.FieldErrorf("query.status", "invalid contract status")
		}
		f.Status = &st
	}
	if v := q.Get("client_contract_id"); v != "" {
		f.ClientContractID = &v
	}
	if v := q.Get("account_key"); v != "" {
		ak := contract.AccountKey(v)
		if _, err := s.acct.GetAccountRow(r.Context(), callerIDFrom(r), ak); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return newAPIError(http.StatusNotFound, "NOT_FOUND", "not found")
			}
			return err
		}
		f.AccountKey = &ak
	}
	if v := q.Get("symbol"); v != "" {
		sym := contract.Symbol(v)
		f.Symbol = &sym
	}
	limit, err := parseLimit(r, 50, 200)
	if err != nil {
		return err
	}
	items, next, err := s.engine.ListContracts(r.Context(), callerIDFrom(r), f, q.Get("cursor"), limit)
	if err != nil {
		return err
	}
	dtos := make([]contractDTO, 0, len(items))
	for _, c := range items {
		dtos = append(dtos, toContractDTO(c))
	}
	resp := struct {
		Items      []contractDTO `json:"items"`
		NextCursor *string       `json:"next_cursor,omitempty"`
	}{Items: dtos}
	if next != "" {
		resp.NextCursor = &next
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) handleGetContract(w http.ResponseWriter, r *http.Request, id string) error {
	c, err := s.engine.GetContract(r.Context(), callerIDFrom(r), contract.ContractID(id))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return newAPIError(http.StatusNotFound, "NOT_FOUND", "not found")
		}
		return err
	}
	writeJSON(w, http.StatusOK, toContractDTO(c))
	return nil
}

func (s *Server) handleListOrders(w http.ResponseWriter, r *http.Request, id string) error {
	orders, err := s.engine.ListOrders(r.Context(), callerIDFrom(r), contract.ContractID(id))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return newAPIError(http.StatusNotFound, "NOT_FOUND", "not found")
		}
		return err
	}
	dtos := make([]orderDTO, 0, len(orders))
	for _, o := range orders {
		dtos = append(dtos, toOrderDTO(o))
	}
	writeJSON(w, http.StatusOK, struct {
		Items []orderDTO `json:"items"`
	}{Items: dtos})
	return nil
}

func (s *Server) handleSendSignal(w http.ResponseWriter, r *http.Request, id string) error {
	body, err := readBody(r)
	if err != nil {
		return err
	}
	input, err := contract.ParseSignal(body)
	if err != nil {
		return err
	}
	input.ContractID = contract.ContractID(id)
	input.CallerID = callerIDFrom(r)
	receipt, err := s.engine.SendSignal(r.Context(), callerIDFrom(r), contract.ContractID(id), input)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return newAPIError(http.StatusNotFound, "NOT_FOUND", "not found")
		}
		return err
	}
	writeJSON(w, http.StatusOK, toSignalReceipt(receipt))
	return nil
}

func (s *Server) handleControl(w http.ResponseWriter, r *http.Request, id, name string) error {
	caller := callerIDFrom(r)
	cid := contract.ContractID(id)
	var (
		c   contract.Contract
		err error
	)
	switch name {
	case "contract_pause":
		c, err = s.engine.PauseContract(r.Context(), caller, cid)
	case "contract_resume":
		c, err = s.engine.ResumeContract(r.Context(), caller, cid)
	case "contract_terminate":
		c, err = s.engine.TerminateContract(r.Context(), caller, cid)
	default:
		return newAPIError(http.StatusNotFound, "NOT_FOUND", "not found")
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return newAPIError(http.StatusNotFound, "NOT_FOUND", "not found")
		}
		return err
	}
	writeJSON(w, http.StatusOK, toContractDTO(c))
	return nil
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) error {
	if err := rejectUnknownQuery(r, "after", "limit", "contract_id", "account_key"); err != nil {
		return err
	}
	q := r.URL.Query()
	limit, err := parseLimit(r, 100, 500)
	if err != nil {
		return err
	}
	var filter store.EventFilter
	if v := q.Get("contract_id"); v != "" {
		cid := contract.ContractID(v)
		filter.ContractID = &cid
	}
	if v := q.Get("account_key"); v != "" {
		ak := contract.AccountKey(v)
		filter.AccountKey = &ak
	}
	page, err := s.engine.ListEvents(r.Context(), callerIDFrom(r), q.Get("after"), limit, filter)
	if err != nil {
		return err
	}
	items := make([]eventDTO, 0, len(page.Items))
	for _, e := range page.Items {
		items = append(items, toEventDTO(e))
	}
	writeJSON(w, http.StatusOK, struct {
		Items      []eventDTO `json:"items"`
		NextCursor string     `json:"next_cursor"`
	}{Items: items, NextCursor: page.NextCursor})
	return nil
}

var _ = json.Marshal
var _ = strings.TrimSpace
var _ = account.ErrAccountNotFound
var _ = engine.ErrCalendarUnavailable
