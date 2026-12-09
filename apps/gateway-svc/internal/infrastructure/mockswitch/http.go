package mockswitch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/phuongdpham/fintech/apps/gateway-svc/internal/domain"
)

type dispatchPayload struct {
	TransferID       string `json:"transfer_id"`
	TenantID         string `json:"tenant_id"`
	Amount           string `json:"amount"`
	Currency         string `json:"currency"`
	Country          string `json:"country"`
	DestinationKind  string `json:"destination_kind"`
	DestinationToken string `json:"destination_token"`
}

type dispatchResponse struct {
	BankRef       string `json:"bank_ref,omitempty"`
	Rejected      bool   `json:"rejected,omitempty"`
	RejectCode    string `json:"reject_code,omitempty"`
	RejectMessage string `json:"reject_message,omitempty"`
}

type statusResponse struct {
	Status        string `json:"status"`
	BankRef       string `json:"bank_ref,omitempty"`
	RejectCode    string `json:"reject_code,omitempty"`
	RejectMessage string `json:"reject_message,omitempty"`
}

// Handler exposes Switch over HTTP for standalone deployment and end-to-end testing.
func (s *Switch) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("POST /v1/transfers", s.handleDispatch)
	mux.HandleFunc("GET /v1/transfers/{id}", s.handleQueryStatus)
	mux.HandleFunc("GET /admin/stats/{id}", s.handleStats)
	mux.HandleFunc("PUT /admin/mode", s.handleSetMode)
	return mux
}

func (s *Switch) handleDispatch(w http.ResponseWriter, r *http.Request) {
	var p dispatchPayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	id, err := uuid.Parse(p.TransferID)
	if err != nil {
		http.Error(w, "invalid transfer_id", http.StatusBadRequest)
		return
	}
	res, err := s.Dispatch(r.Context(), domain.BankDispatchRequest{
		TransferID: id,
		TenantID:   p.TenantID,
		Amount:     domain.Amount(p.Amount),
		Currency:   domain.Currency(p.Currency),
		Country:    p.Country,
		Destination: domain.OutboundDestination{
			Kind:  p.DestinationKind,
			Token: p.DestinationToken,
		},
	})
	if err != nil {
		if errors.Is(err, domain.ErrSwitchAmbiguousTimeout) {
			http.Error(w, err.Error(), http.StatusGatewayTimeout)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	code := http.StatusOK
	if res.Rejected {
		code = http.StatusUnprocessableEntity
	}
	writeJSON(w, code, dispatchResponse{
		BankRef:       res.BankRef,
		Rejected:      res.Rejected,
		RejectCode:    res.RejectCode,
		RejectMessage: res.RejectMessage,
	})
}

func (s *Switch) handleQueryStatus(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid transfer_id", http.StatusBadRequest)
		return
	}
	res, err := s.QueryStatus(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, statusResponse{
		Status:        string(res.Status),
		BankRef:       res.BankRef,
		RejectCode:    res.RejectCode,
		RejectMessage: res.RejectMessage,
	})
}

func (s *Switch) handleStats(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid transfer_id", http.StatusBadRequest)
		return
	}
	dispatchCount, queryCount := s.Stats(id)
	writeJSON(w, http.StatusOK, map[string]int{
		"dispatch_count": dispatchCount,
		"query_count":    queryCount,
	})
}

func (s *Switch) handleSetMode(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	mode, err := ParseFaultMode(body.Mode)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.SetDefaultMode(mode)
	writeJSON(w, http.StatusOK, map[string]string{"mode": string(mode)})
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}

// HTTPClient calls a standalone mockswitch HTTP server and implements domain.BankSwitch.
type HTTPClient struct {
	baseURL    string
	httpClient *http.Client
}

func NewHTTPClient(baseURL string, timeout time.Duration) *HTTPClient {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	return &HTTPClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: &http.Client{Timeout: timeout},
	}
}

func (c *HTTPClient) Dispatch(ctx context.Context, req domain.BankDispatchRequest) (domain.BankDispatchResult, error) {
	body, err := json.Marshal(dispatchPayload{
		TransferID:       req.TransferID.String(),
		TenantID:         req.TenantID,
		Amount:           req.Amount.String(),
		Currency:         req.Currency.String(),
		Country:          req.Country,
		DestinationKind:  req.Destination.Kind,
		DestinationToken: req.Destination.Token,
	})
	if err != nil {
		return domain.BankDispatchResult{}, err
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/transfers", bytes.NewReader(body))
	if err != nil {
		return domain.BankDispatchResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		// Any network/timeout failure on Dispatch is ambiguous — never assume not-debited.
		return domain.BankDispatchResult{}, fmt.Errorf("%w: %v", domain.ErrSwitchAmbiguousTimeout, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 500 {
		return domain.BankDispatchResult{}, fmt.Errorf("%w: switch returned HTTP %d", domain.ErrSwitchAmbiguousTimeout, resp.StatusCode)
	}

	var out dispatchResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return domain.BankDispatchResult{}, fmt.Errorf("%w: decode switch response: %v", domain.ErrSwitchAmbiguousTimeout, err)
	}
	return domain.BankDispatchResult{
		BankRef:       out.BankRef,
		Rejected:      out.Rejected || resp.StatusCode == http.StatusUnprocessableEntity,
		RejectCode:    out.RejectCode,
		RejectMessage: out.RejectMessage,
	}, nil
}

func (c *HTTPClient) QueryStatus(ctx context.Context, transferID uuid.UUID) (domain.BankStatusResult, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/transfers/"+transferID.String(), nil)
	if err != nil {
		return domain.BankStatusResult{}, err
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return domain.BankStatusResult{}, fmt.Errorf("query switch status: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return domain.BankStatusResult{}, fmt.Errorf("query switch status: HTTP %d", resp.StatusCode)
	}

	var out statusResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return domain.BankStatusResult{}, fmt.Errorf("decode switch status: %w", err)
	}
	return domain.BankStatusResult{
		Status:        domain.SwitchStatus(out.Status),
		BankRef:       out.BankRef,
		RejectCode:    out.RejectCode,
		RejectMessage: out.RejectMessage,
	}, nil
}
