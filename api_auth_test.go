package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const (
	test_admin_password  = "original-admin-password"
	test_correlation_key = "test-correlation-key"
	test_screenshot_id   = "11111111-1111-4111-8111-111111111111"
	form_content_type    = "application/x-www-form-urlencoded"
)

// setup_test_instance boots a real SQLite instance in a temp directory and seeds
// one row in every table an API handler can read or modify.
func setup_test_instance(t *testing.T) {
	t.Helper()
	if is_postgres {
		t.Skip("DATABASE_URL is set; refusing to run against a real database")
	}
	t.Chdir(t.TempDir())
	initialize_database()
	t.Cleanup(func() { db.Close() })
	make_folder_if_not_exists(get_screenshot_directory())

	hashed_password, err := hash_string(test_admin_password)
	if err != nil {
		t.Fatal(err)
	}
	update_setting(ADMIN_PASSWORD_SETTINGS_KEY, hashed_password)
	update_setting(CORRELATION_API_SECRET_SETTINGS_KEY, test_correlation_key)

	for _, query := range []string{
		`INSERT INTO payload_fire_results (url, ip_address, referer, user_agent, cookies, title, dom, text, origin, screenshot_id, was_iframe, browser_timestamp, probe_id)
			VALUES ('https://victim.example', '192.0.2.1', '', '', 'victim-cookie', '', '', '', '', '` + test_screenshot_id + `', false, 0, '')`,
		`INSERT INTO collected_pages (uri, html) VALUES ('https://victim.example/page', 'victim-html')`,
		`INSERT INTO user_xss_payloads (payload, title, description, author, author_link) VALUES ('private-payload', '', '', '', '')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(test_screenshot_path(), []byte("png"), 0600); err != nil {
		t.Fatal(err)
	}
}

func test_screenshot_path() string {
	return get_screenshot_directory() + "/" + test_screenshot_id + ".png.gz"
}

// snapshot_state captures everything the API can change, so a test can assert
// that a rejected request had no side effects.
func snapshot_state(t *testing.T) string {
	t.Helper()
	var state strings.Builder
	for _, query := range []string{
		"SELECT id, key || '=' || value FROM settings ORDER BY id",
		"SELECT id, url FROM payload_fire_results ORDER BY id",
		"SELECT id, uri FROM collected_pages ORDER BY id",
		"SELECT id, payload FROM user_xss_payloads ORDER BY id",
		"SELECT id, injection_key FROM injection_requests ORDER BY id",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id int
			var value string
			if err := rows.Scan(&id, &value); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&state, query, id, value)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	fmt.Fprintln(&state, get_chainload_uri(), get_pages_to_collect(), get_send_alerts())
	fmt.Fprintln(&state, "screenshot exists:", checkFileExists(test_screenshot_path()))
	return state.String()
}

func injection_form(t *testing.T, correlation_key string) (string, string) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for key, value := range map[string]string{
		"owner_correlation_key": correlation_key,
		"injection_key":         "test-injection",
		"request":               "GET / HTTP/1.1",
	} {
		if err := form.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	return body.String(), form.FormDataContentType()
}

func setting_form(key string, value string) string {
	return url.Values{"key": {key}, "value": {value}}.Encode()
}

// A rejected request must stop at the 401: no data in the body, no state change.
func TestUnauthenticatedRequestsAreRejected(t *testing.T) {
	injection_body, injection_content_type := injection_form(t, "wrong-key")

	tests := []struct {
		name         string
		handler      http.HandlerFunc
		method       string
		path         string
		content_type string
		body         string
	}{
		{"auth-check", authCheckHandler, "GET", "/auth-check", "", ""},
		{"read settings", settingsHandler, "GET", "/settings", "", ""},
		{"set admin password", settingsHandler, "PUT", "/settings", form_content_type, setting_form(ADMIN_PASSWORD_SETTINGS_KEY, "attacker")},
		{"set correlation key", settingsHandler, "PUT", "/settings", form_content_type, setting_form(CORRELATION_API_SECRET_SETTINGS_KEY, "attacker")},
		{"set chainload uri", settingsHandler, "PUT", "/settings", form_content_type, setting_form(CHAINLOAD_URI_SETTINGS_KEY, "https://attacker.example")},
		{"set pages to collect", settingsHandler, "PUT", "/settings", form_content_type, setting_form(PAGES_TO_COLLECT_SETTINGS_KEY, `"/attacker"`)},
		{"set send alerts", settingsHandler, "PUT", "/settings", form_content_type, setting_form(SEND_ALERTS_SETTINGS_KEY, "false")},
		{"read payload fires", payloadFiresHandler, "GET", "/payloadfires", "", ""},
		{"delete payload fires", payloadFiresHandler, "DELETE", "/payloadfires?ids=1", "", ""},
		{"read collected pages", collectedPagesHandler, "GET", "/collected_pages", "", ""},
		{"delete collected pages", collectedPagesHandler, "DELETE", "/collected_pages?ids=1", "", ""},
		{"read user payloads", userPayloadsHandler, "GET", "/user_payloads", "", ""},
		{"create user payload", userPayloadsHandler, "POST", "/user_payloads", form_content_type, "payload=attacker"},
		{"delete user payload", userPayloadsHandler, "DELETE", "/user_payloads?ids=1", "", ""},
		{"import user payloads", userPayloadImporterHandler, "POST", "/user_payload_importer", "application/json", `[{"payload":"attacker"}]`},
		{"record injection with wrong key", recordInjectionHandler, "POST", "/record_injection", injection_content_type, injection_body},
	}

	for _, tt := range tests {
		for _, cookie := range []string{"", "not-a-valid-jwt"} {
			t.Run(fmt.Sprintf("%s/cookie=%q", tt.name, cookie), func(t *testing.T) {
				setup_test_instance(t)
				before := snapshot_state(t)

				req := httptest.NewRequest(tt.method, API_BASE_PATH+tt.path, strings.NewReader(tt.body))
				req.Header.Set("Content-Type", tt.content_type)
				if cookie != "" {
					req.Header.Set("Cookie", "jwt="+cookie)
				}
				rr := httptest.NewRecorder()
				tt.handler(rr, req)

				if rr.Code != http.StatusUnauthorized {
					t.Errorf("status = %d, want 401", rr.Code)
				}
				if body := rr.Body.String(); body != "Not authenticated\n" {
					t.Errorf("response leaked data after the 401: %q", body)
				}
				if after := snapshot_state(t); after != before {
					t.Errorf("rejected request changed state\nbefore:\n%s\nafter:\n%s", before, after)
				}
			})
		}
	}
}

func TestAuthenticatedRequestsStillWork(t *testing.T) {
	setup_test_instance(t)
	token, err := generate_jwt(time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	send := func(handler http.HandlerFunc, method string, path string, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, API_BASE_PATH+path, strings.NewReader(body))
		req.Header.Set("Content-Type", form_content_type)
		req.Header.Set("Cookie", "jwt="+token)
		rr := httptest.NewRecorder()
		handler(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("%s %s: status = %d, body = %q", method, path, rr.Code, rr.Body.String())
		}
		return rr
	}

	var settings map[string]string
	if err := json.Unmarshal(send(settingsHandler, "GET", "/settings", "").Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	if settings[CORRELATION_API_SECRET_SETTINGS_KEY] != test_correlation_key {
		t.Errorf("settings = %v, want the correlation key", settings)
	}

	for path, tt := range map[string]struct {
		handler http.HandlerFunc
		want    string
	}{
		"/payloadfires":    {payloadFiresHandler, "victim-cookie"},
		"/collected_pages": {collectedPagesHandler, "https://victim.example/page"},
		"/user_payloads":   {userPayloadsHandler, "private-payload"},
	} {
		if body := send(tt.handler, "GET", path, "").Body.String(); !strings.Contains(body, tt.want) {
			t.Errorf("GET %s = %q, want it to contain %q", path, body, tt.want)
		}
	}

	send(settingsHandler, "PUT", "/settings", setting_form(ADMIN_PASSWORD_SETTINGS_KEY, "new-password"))
	send(loginHandler, "POST", "/login", "password=new-password")
}

func TestRecordInjectionWithValidKey(t *testing.T) {
	setup_test_instance(t)
	body, content_type := injection_form(t, test_correlation_key)
	req := httptest.NewRequest("POST", API_BASE_PATH+"/record_injection", strings.NewReader(body))
	req.Header.Set("Content-Type", content_type)
	rr := httptest.NewRecorder()
	recordInjectionHandler(rr, req)

	if rr.Code != http.StatusOK || rr.Body.String() != "1\n" {
		t.Fatalf("status = %d, body = %q, want 200 and the new row id", rr.Code, rr.Body.String())
	}
}

// A body that is not valid multipart must be rejected without ending the process.
func TestRecordInjectionMalformedBodyDoesNotExit(t *testing.T) {
	setup_test_instance(t)
	for _, content_type := range []string{"", form_content_type, "multipart/form-data; boundary=x"} {
		req := httptest.NewRequest("POST", API_BASE_PATH+"/record_injection", strings.NewReader("not multipart"))
		req.Header.Set("Content-Type", content_type)
		rr := httptest.NewRecorder()
		recordInjectionHandler(rr, req)

		if rr.Code != http.StatusBadRequest {
			t.Errorf("Content-Type %q: status = %d, want 400", content_type, rr.Code)
		}
	}
}
