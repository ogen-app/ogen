package zernio

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"
)

func newTestClient(stub *stubServer) *Client {
	return NewClient(StaticKey("test-key"), stub.URL, ClientOpts{Timeout: time.Second})
}

func TestListConnectTargetsPinterest(t *testing.T) {
	boards := []map[string]string{
		{"id": "b1", "name": "Recipes", "privacy": "PUBLIC", "description": "Food"},
		{"id": "b2", "name": "Spring launch", "privacy": "SECRET"},
	}
	cases := []struct {
		name string
		cb   ConnectCallback
		// route the stub serves, or "" for none.
		route string
	}{
		{name: "boards on the redirect", cb: ConnectCallback{Boards: mustJSON(t, boards)}},
		{name: "boards behind the pending-data token", cb: ConnectCallback{PendingDataToken: "pd1"}, route: "/connect/pending-data"},
		{name: "boards from the select-board list", cb: ConnectCallback{TempToken: "temp", ConnectToken: "ct"}, route: "/connect/pinterest/select-board"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := newStubServer()
			defer stub.Close()
			var sawToken string
			if tc.route != "" {
				stub.handle("GET", tc.route, func(w http.ResponseWriter, r *http.Request) {
					sawToken = r.Header.Get("X-Connect-Token") + r.URL.Query().Get("token")
					jsonResponse(http.StatusOK, map[string]any{"boards": boards})(w, r)
				})
			}
			sel, err := newTestClient(stub).ListConnectTargets(t.Context(), "pinterest", "p1", tc.cb)
			if err != nil {
				t.Fatalf("ListConnectTargets: %v", err)
			}
			if tc.route != "" && sawToken == "" {
				t.Errorf("%s was called without its token", tc.route)
			}
			if len(sel.Targets) != 2 {
				t.Fatalf("targets: got %d want 2", len(sel.Targets))
			}
			got := sel.Targets[0]
			if got.ID != "b1" || got.Name != "Recipes" || got.Kind != KindBoard || got.Privacy != "public" || got.Description != "Food" {
				t.Errorf("target[0]: %+v", got)
			}
			if sel.Targets[1].Privacy != "secret" {
				t.Errorf("target[1] privacy: %q", sel.Targets[1].Privacy)
			}
		})
	}
}

func TestSelectConnectTargetPinterest(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	var body map[string]any
	stub.handle("POST", "/connect/pinterest/select-board", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		jsonResponse(http.StatusOK, map[string]any{"account": map[string]string{"accountId": "acc_9", "defaultBoardName": "Recipes"}})(w, r)
	})
	accountID, err := newTestClient(stub).SelectConnectTarget(t.Context(), "pinterest", "p1", "temp", "ct",
		ConnectTarget{ID: "b1", Name: "Recipes", Kind: KindBoard}, json.RawMessage(`{"id":"u1"}`))
	if err != nil {
		t.Fatalf("SelectConnectTarget: %v", err)
	}
	if accountID != "acc_9" {
		t.Errorf("account id: got %q want acc_9", accountID)
	}
	if body["boardId"] != "b1" || body["boardName"] != "Recipes" || body["tempToken"] != "temp" {
		t.Errorf("body: %v", body)
	}
}

func TestListPinterestBoards(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	stub.handle("GET", "/accounts/acc_1/pinterest-boards", jsonResponse(http.StatusOK, map[string]any{
		"boards": []map[string]string{{"id": "b1", "name": "Recipes", "privacy": "PROTECTED"}, {"name": "no id"}},
	}))
	got, err := newTestClient(stub).ListPinterestBoards(t.Context(), "acc_1")
	if err != nil {
		t.Fatalf("ListPinterestBoards: %v", err)
	}
	if len(got) != 1 || got[0].Privacy != BoardProtected {
		t.Errorf("boards: %+v", got)
	}
}

func TestListPinterestBoardsReconnect(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusConflict} {
		stub := newStubServer()
		stub.handle("GET", "/accounts/acc_1/pinterest-boards", jsonResponse(status, map[string]string{"error": "reconnect_required"}))
		_, err := newTestClient(stub).ListPinterestBoards(t.Context(), "acc_1")
		stub.Close()
		if !NeedsReconnect(err) {
			t.Errorf("status %d: NeedsReconnect false for %v", status, err)
		}
	}
}

func TestCreatePinterestBoard(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	var body map[string]string
	stub.handle("POST", "/accounts/acc_1/pinterest-boards", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		jsonResponse(http.StatusCreated, map[string]any{"board": map[string]string{"id": "b9", "name": "Spring salads", "privacy": "SECRET", "url": "https://pinterest.com/x/spring-salads"}})(w, r)
	})
	got, err := newTestClient(stub).CreatePinterestBoard(t.Context(), "acc_1", "Spring salads", "", BoardSecret)
	if err != nil {
		t.Fatalf("CreatePinterestBoard: %v", err)
	}
	if body["privacy"] != "SECRET" || body["name"] != "Spring salads" {
		t.Errorf("body: %v", body)
	}
	if _, ok := body["description"]; ok {
		t.Errorf("empty description was sent")
	}
	if got.ID != "b9" || got.Privacy != BoardSecret || got.URL == "" {
		t.Errorf("board: %+v", got)
	}
}

func TestCreatePinterestBoardNameTaken(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	stub.handle("POST", "/accounts/acc_1/pinterest-boards", jsonResponse(http.StatusBadGateway, map[string]string{"error": "Pinterest rejected the request"}))
	_, err := newTestClient(stub).CreatePinterestBoard(t.Context(), "acc_1", "Recipes", "", "")
	if !errors.Is(err, ErrBoardNameTaken) {
		t.Errorf("err: %v, want ErrBoardNameTaken", err)
	}
}

func TestSetDefaultPinterestBoard(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	var body map[string]string
	stub.handle("PUT", "/accounts/acc_1/pinterest-boards", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		jsonResponse(http.StatusOK, map[string]string{"message": "ok"})(w, r)
	})
	if err := newTestClient(stub).SetDefaultPinterestBoard(t.Context(), "acc_1", PinterestBoard{ID: "b1", Name: "Recipes"}); err != nil {
		t.Fatalf("SetDefaultPinterestBoard: %v", err)
	}
	if body["defaultBoardId"] != "b1" || body["defaultBoardName"] != "Recipes" {
		t.Errorf("body: %v", body)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
