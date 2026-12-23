package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

type failing_response_writer struct {
	http.ResponseWriter
}

func (failing_response_writer) Write([]byte) (int, error) {
	return 0, errors.New("connection reset by peer")
}

func TestHandlersSurviveFailedWrite(t *testing.T) {
	setup_test_instance(t)
	if err := os.WriteFile("probe.js", []byte("probe"), 0600); err != nil {
		t.Fatal(err)
	}
	for path, handler := range map[string]http.HandlerFunc{
		"/":       probeHandler,
		"/health": healthHandler,
	} {
		handler(failing_response_writer{httptest.NewRecorder()}, httptest.NewRequest("GET", path, nil))
	}
}

func TestProbeReturnsErrorWhenFileIsUnreadable(t *testing.T) {
	setup_test_instance(t) // the temp directory has no probe.js
	rr := httptest.NewRecorder()
	probeHandler(rr, httptest.NewRequest("GET", "/", nil))

	if rr.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rr.Code)
	}
}

// The callback is processed in a goroutine, where a panic ends the process.
func TestCallbackIsSavedWhenCorrelationLookupFails(t *testing.T) {
	setup_test_instance(t)
	if _, err := db.Exec("DROP TABLE injection_requests"); err != nil {
		t.Fatal(err)
	}

	body, content_type := injection_form(t, "")
	req := httptest.NewRequest("POST", "/js_callback", strings.NewReader(body))
	req.Header.Set("Content-Type", content_type)
	jscallbackHandler(httptest.NewRecorder(), req)

	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		saved, err := db_single_item_query("SELECT 1 FROM payload_fire_results WHERE probe_id = $1", "test-injection").toBool()
		if err != nil {
			t.Fatal(err)
		}
		if saved {
			return
		}
	}
	t.Error("payload fire was not saved")
}

func TestPrepareExecuteReturnsPrepareError(t *testing.T) {
	setup_test_instance(t)
	if _, err := db_prepare_execute("INSERT INTO missing_table (id) VALUES ($1)", 1); err == nil {
		t.Error("want an error for a statement that cannot be prepared")
	}
}

// An unparseable value would be saved and then stop the server on every start.
func TestInvalidSendAlertsIsRejected(t *testing.T) {
	setup_test_instance(t)
	token, err := generate_jwt(time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot_state(t)

	req := httptest.NewRequest("PUT", API_BASE_PATH+"/settings", strings.NewReader(setting_form(SEND_ALERTS_SETTINGS_KEY, "maybe")))
	req.Header.Set("Content-Type", form_content_type)
	req.Header.Set("Cookie", "jwt="+token)
	rr := httptest.NewRecorder()
	settingsHandler(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rr.Code)
	}
	if after := snapshot_state(t); after != before {
		t.Errorf("rejected value changed state\nbefore:\n%s\nafter:\n%s", before, after)
	}
}
