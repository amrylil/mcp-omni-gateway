package main

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type Product struct {
	SKU      string  `json:"sku"`
	Name     string  `json:"name"`
	Category string  `json:"category"`
	PriceUSD float64 `json:"price_usd"`
	Stock    int     `json:"stock"`
}

type Order struct {
	OrderID       string  `json:"order_id"`
	CustomerName  string  `json:"customer_name"`
	ItemSummary   string  `json:"item_summary"`
	TotalUSD      float64 `json:"total_usd"`
	PaymentStatus string  `json:"payment_status"` // PAID | UNPAID | REFUNDED
	OrderStatus   string  `json:"order_status"`   // PROCESSING | SHIPPED | PENDING_PAYMENT | REFUNDED
	TrackingCode  string  `json:"tracking_code,omitempty"`
	UpdatedAt     string  `json:"updated_at"`
}

type storeState struct {
	mu       sync.RWMutex
	products []Product
	orders   map[string]Order
}

func newStoreState() *storeState {
	now := time.Now().UTC().Format(time.RFC3339)
	return &storeState{
		products: []Product{
			{SKU: "OMN-KB-01", Name: "Mechanical Keyboard 75%", Category: "electronics", PriceUSD: 129.00, Stock: 18},
			{SKU: "OMN-MS-02", Name: "Ergonomic Wireless Mouse", Category: "electronics", PriceUSD: 69.50, Stock: 34},
			{SKU: "OMN-HD-03", Name: "Studio ANC Headphones", Category: "audio", PriceUSD: 199.00, Stock: 11},
			{SKU: "OMN-HB-04", Name: "USB-C 8-in-1 Hub", Category: "accessories", PriceUSD: 49.00, Stock: 42},
		},
		orders: map[string]Order{
			"ORD-1001": {
				OrderID:       "ORD-1001",
				CustomerName:  "Alice Johnson",
				ItemSummary:   "1x Mechanical Keyboard 75%",
				TotalUSD:      129.00,
				PaymentStatus: "PAID",
				OrderStatus:   "SHIPPED",
				TrackingCode:  "TRK-99812045",
				UpdatedAt:     now,
			},
			"ORD-1002": {
				OrderID:       "ORD-1002",
				CustomerName:  "Bob Martinez",
				ItemSummary:   "1x Studio ANC Headphones + 1x USB-C 8-in-1 Hub",
				TotalUSD:      248.00,
				PaymentStatus: "UNPAID",
				OrderStatus:   "PENDING_PAYMENT",
				UpdatedAt:     now,
			},
			"ORD-1003": {
				OrderID:       "ORD-1003",
				CustomerName:  "Clara Chen",
				ItemSummary:   "2x Ergonomic Wireless Mouse",
				TotalUSD:      139.00,
				PaymentStatus: "PAID",
				OrderStatus:   "PROCESSING",
				UpdatedAt:     now,
			},
		},
	}
}

func main() {
	addr := strings.TrimSpace(os.Getenv("DEMO_STORE_ADDR"))
	if addr == "" {
		addr = ":8090"
	}
	expectedAPIKey := strings.TrimSpace(os.Getenv("DEMO_STORE_API_KEY"))

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	st := newStoreState()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "service": "demo-store"})
	})

	mux.HandleFunc("GET /api/products", requireKey(expectedAPIKey, logger, func(w http.ResponseWriter, r *http.Request) {
		q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
		cat := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("category")))

		st.mu.RLock()
		defer st.mu.RUnlock()

		var matches []Product
		for _, p := range st.products {
			if cat != "" && strings.ToLower(p.Category) != cat {
				continue
			}
			if q != "" && !strings.Contains(strings.ToLower(p.Name), q) && !strings.Contains(strings.ToLower(p.SKU), q) {
				continue
			}
			matches = append(matches, p)
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"count":  len(matches),
			"data":   matches,
		})
	}))

	mux.HandleFunc("GET /api/orders/{order_id}", requireKey(expectedAPIKey, logger, func(w http.ResponseWriter, r *http.Request) {
		orderID := strings.ToUpper(strings.TrimSpace(r.PathValue("order_id")))
		st.mu.RLock()
		ord, ok := st.orders[orderID]
		st.mu.RUnlock()
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"status":  "error",
				"message": fmt.Sprintf("Order %q not found", orderID),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"data":   ord,
		})
	}))

	mux.HandleFunc("POST /api/payments/qr", requireKey(expectedAPIKey, logger, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			OrderID string `json:"order_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": "invalid JSON body"})
			return
		}
		orderID := strings.ToUpper(strings.TrimSpace(req.OrderID))

		st.mu.RLock()
		ord, ok := st.orders[orderID]
		st.mu.RUnlock()
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]any{"status": "error", "message": fmt.Sprintf("Order %q not found", orderID)})
			return
		}
		if ord.PaymentStatus != "UNPAID" {
			writeJSON(w, http.StatusConflict, map[string]any{"status": "error", "message": fmt.Sprintf("Order %s is already %s", orderID, ord.PaymentStatus)})
			return
		}

		refID := fmt.Sprintf("PAY-%s-%d", orderID, time.Now().Unix()%10000)
		expiresAt := time.Now().UTC().Add(30 * time.Minute).Format(time.RFC3339)
		qrPayload := fmt.Sprintf("OMNIPAY://pay?ref=%s&order=%s&amount=%.2f&currency=USD&exp=%s", refID, orderID, ord.TotalUSD, expiresAt)

		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"data": map[string]any{
				"reference_id": refID,
				"order_id":     orderID,
				"amount_usd":   ord.TotalUSD,
				"expires_at":   expiresAt,
				"qr_string":    qrPayload,
			},
		})
	}))

	mux.HandleFunc("POST /api/refunds", requireKey(expectedAPIKey, logger, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			OrderID string  `json:"order_id"`
			Reason  string  `json:"reason"`
			Amount  float64 `json:"amount"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": "invalid JSON body"})
			return
		}
		orderID := strings.ToUpper(strings.TrimSpace(req.OrderID))
		if orderID == "" || strings.TrimSpace(req.Reason) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"status": "error", "message": "order_id and reason are required"})
			return
		}

		st.mu.Lock()
		ord, ok := st.orders[orderID]
		if !ok {
			st.mu.Unlock()
			writeJSON(w, http.StatusNotFound, map[string]any{"status": "error", "message": fmt.Sprintf("Order %q not found", orderID)})
			return
		}
		if ord.PaymentStatus != "PAID" {
			st.mu.Unlock()
			writeJSON(w, http.StatusConflict, map[string]any{"status": "error", "message": fmt.Sprintf("Only PAID orders can be refunded (current: %s)", ord.PaymentStatus)})
			return
		}

		refundAmount := req.Amount
		if refundAmount <= 0 || refundAmount > ord.TotalUSD {
			refundAmount = ord.TotalUSD
		}
		ord.PaymentStatus = "REFUNDED"
		ord.OrderStatus = "REFUNDED"
		ord.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		st.orders[orderID] = ord
		st.mu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok",
			"data": map[string]any{
				"refund_id":     fmt.Sprintf("RF-%s-%d", orderID, time.Now().Unix()%10000),
				"order_id":      orderID,
				"refunded_usd":  refundAmount,
				"reason":        strings.TrimSpace(req.Reason),
				"actor_phone":   r.Header.Get("X-Actor-Phone"),
				"actor_source":  r.Header.Get("X-Actor-Source"),
				"request_id":    r.Header.Get("X-Request-ID"),
				"refund_status": "APPROVED",
			},
		})
	}))

	logger.Info("demo_store_started", "addr", addr)
	srv := &http.Server{
		Addr:         addr,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 15 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		logger.Error("demo_store_failed", "error", err)
		os.Exit(1)
	}
}

func requireKey(expected string, logger *slog.Logger, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		logger.Info("demo_store_request",
			"method", r.Method,
			"path", r.URL.Path,
			"actor_source", r.Header.Get("X-Actor-Source"),
			"actor_phone", r.Header.Get("X-Actor-Phone"),
			"request_id", r.Header.Get("X-Request-ID"),
		)
		if expected != "" {
			got := strings.TrimSpace(r.Header.Get("X-API-Key"))
			if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]any{"status": "error", "message": "invalid X-API-Key"})
				return
			}
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}
