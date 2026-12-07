package resetcoord

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAPICreditReservationRequiresExactBoundReceipt(t *testing.T) {
	const instance = "credit-coordinator"
	want := APICreditReserveRequest{
		Organisation: strings.Repeat("a", 64), RequestID: strings.Repeat("b", 32),
		AvailableMicros: 10_000_000, CostMicros: 3_000_000, ObservedAt: 1000, ExpiresAt: 2000,
	}
	for _, tc := range []struct {
		name         string
		echoInstance string
		mutate       func(*apiCreditReceipt)
		wantErr      bool
	}{
		{"matching", instance, func(*apiCreditReceipt) {}, false},
		{"different instance", "other", func(*apiCreditReceipt) {}, true},
		{"different reservation ID", instance, func(r *apiCreditReceipt) { r.RequestID = strings.Repeat("c", 32) }, true},
		{"different organisation", instance, func(r *apiCreditReceipt) { r.Organisation = strings.Repeat("d", 64) }, true},
		{"different cost", instance, func(r *apiCreditReceipt) { r.CostMicros++ }, true},
		{"not reserved", instance, func(r *apiCreditReceipt) { r.Reserved = false }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got APICreditReserveRequest
				if r.Method != http.MethodPost || r.URL.Path != "/v1/api-credit-reserve" ||
					r.Header.Get("Authorization") != "Bearer "+testBearer || r.Header.Get(instanceHeader) != instance ||
					json.NewDecoder(r.Body).Decode(&got) != nil || got != want {
					t.Error("unexpected credit reservation request")
				}
				w.Header().Set(instanceHeader, tc.echoInstance)
				receipt := apiCreditReceipt{Reserved: true, Organisation: want.Organisation, RequestID: want.RequestID, CostMicros: want.CostMicros}
				tc.mutate(&receipt)
				_ = json.NewEncoder(w).Encode(receipt)
			}))
			defer server.Close()
			client, err := New(server.URL, testBearer, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			if err := client.ReserveAPICredit(t.Context(), want); err == nil {
				t.Fatal("unbound client reserved credit")
			}
			bound, err := client.BindInstance(instance)
			if err != nil {
				t.Fatal(err)
			}
			if err := bound.ReserveAPICredit(t.Context(), want); (err != nil) != tc.wantErr {
				t.Fatalf("reservation error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}
