package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/thushan/olla/internal/adapter/auth"
)

func TestAuthorizeModelAllowsPermittedModel(t *testing.T) {
	app := &Application{}
	pr := usageTestRequest("nat")
	pr.model = "default-model"

	req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	req = req.WithContext(auth.WithIdentity(req.Context(), auth.Identity{
		Name:          "nat",
		AllowedModels: []string{"default-model"},
	}))

	if !app.authorizeModel(httptest.NewRecorder(), req, pr) {
		t.Fatal("an allowlisted model was refused")
	}
}

func TestAuthorizeModelRejectsDisallowedModel(t *testing.T) {
	app := &Application{}
	pr := usageTestRequest("nat")
	pr.model = "some-other-model"

	req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	req = req.WithContext(auth.WithIdentity(req.Context(), auth.Identity{
		Name:          "nat",
		AllowedModels: []string{"default-model"},
	}))

	rec := httptest.NewRecorder()
	if app.authorizeModel(rec, req, pr) {
		t.Fatal("a model outside the allowlist was allowed")
	}
	if rec.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rec.Code)
	}
	var body struct {
		Error struct {
			Message string `json:"message"`
			Code    int    `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body is not JSON: %v", err)
	}
	if body.Error.Code != http.StatusForbidden || body.Error.Message == "" {
		t.Errorf("unexpected error body: %+v", body)
	}
}

func TestAuthorizeModelWithoutIdentityIsUnrestricted(t *testing.T) {
	// Auth disabled: every request is unattributed and unrestricted.
	app := &Application{}
	pr := usageTestRequest("")
	pr.model = "anything"

	req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	if !app.authorizeModel(httptest.NewRecorder(), req, pr) {
		t.Fatal("a request with no identity was refused")
	}
}

func TestAuthorizeModelWithWildcardAllowsAnything(t *testing.T) {
	app := &Application{}
	pr := usageTestRequest("nat")
	pr.model = "anything"

	req := httptest.NewRequest(http.MethodPost, "/olla/proxy/v1/chat/completions", nil)
	req = req.WithContext(auth.WithIdentity(req.Context(), auth.Identity{
		Name:          "nat",
		AllowedModels: []string{"*"},
	}))

	if !app.authorizeModel(httptest.NewRecorder(), req, pr) {
		t.Fatal(`["*"] should allow any model`)
	}
}
