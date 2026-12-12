package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/sailorhq/sailor/internal/types"
	v1 "github.com/sailorhq/sailor/pkg/core/v1"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap/zaptest"
)

func TestGetProjects(t *testing.T) {
	tests := []struct {
		name           string
		setupMock      func(*MockSail)
		setting        *v1.SailorSetting
		expectedStatus int
		checkResponse  func(t *testing.T, body []byte)
	}{
		{
			name: "returns project with sailor_uri",
			setupMock: func(m *MockSail) {
				m.GetProjectsFunc = func() ([]types.Project, error) {
					return []types.Project{{Ns: "myns", App: "myapp"}}, nil
				}
			},
			setting: &v1.SailorSetting{
				AccessKey: "ak123",
				SecretKey: "sk456",
				HostURL:   "sailor.example.com:5000",
			},
			expectedStatus: http.StatusOK,
			checkResponse: func(t *testing.T, body []byte) {
				var result []v1.ProjectListItem
				if err := json.Unmarshal(body, &result); err != nil {
					t.Fatalf("failed to unmarshal response: %v", err)
				}
				if len(result) != 1 {
					t.Fatalf("expected 1 project, got %d", len(result))
				}
				if result[0].Ns != "myns" || result[0].App != "myapp" {
					t.Errorf("unexpected project fields: %+v", result[0])
				}
				expected := "sailor://ak123:sk456@sailor.example.com:5000/myns/myapp"
				if result[0].SailorURI != expected {
					t.Errorf("expected sailor_uri %q, got %q", expected, result[0].SailorURI)
				}
			},
		},
		{
			name: "each project gets its own sailor_uri",
			setupMock: func(m *MockSail) {
				m.GetProjectsFunc = func() ([]types.Project, error) {
					return []types.Project{
						{Ns: "ns1", App: "app1"},
						{Ns: "ns2", App: "app2"},
					}, nil
				}
			},
			setting: &v1.SailorSetting{
				AccessKey: "myak",
				SecretKey: "mysk",
				HostURL:   "localhost:8080",
			},
			expectedStatus: http.StatusOK,
			checkResponse: func(t *testing.T, body []byte) {
				var result []v1.ProjectListItem
				if err := json.Unmarshal(body, &result); err != nil {
					t.Fatalf("failed to unmarshal response: %v", err)
				}
				if len(result) != 2 {
					t.Fatalf("expected 2 projects, got %d", len(result))
				}
				cases := []struct{ ns, app, uri string }{
					{"ns1", "app1", "sailor://myak:mysk@localhost:8080/ns1/app1"},
					{"ns2", "app2", "sailor://myak:mysk@localhost:8080/ns2/app2"},
				}
				for i, c := range cases {
					if result[i].Ns != c.ns || result[i].App != c.app {
						t.Errorf("[%d] unexpected project fields: %+v", i, result[i])
					}
					if result[i].SailorURI != c.uri {
						t.Errorf("[%d] expected sailor_uri %q, got %q", i, c.uri, result[i].SailorURI)
					}
				}
			},
		},
		{
			name: "returns empty array when no projects exist",
			setupMock: func(m *MockSail) {
				m.GetProjectsFunc = func() ([]types.Project, error) {
					return []types.Project{}, nil
				}
			},
			setting:        &v1.SailorSetting{},
			expectedStatus: http.StatusOK,
			checkResponse: func(t *testing.T, body []byte) {
				var result []v1.ProjectListItem
				if err := json.Unmarshal(body, &result); err != nil {
					t.Fatalf("failed to unmarshal response: %v", err)
				}
				if len(result) != 0 {
					t.Errorf("expected 0 projects, got %d", len(result))
				}
			},
		},
		{
			name: "returns 500 on sail error",
			setupMock: func(m *MockSail) {
				m.GetProjectsFunc = func() ([]types.Project, error) {
					return nil, errors.New("db read failure")
				}
			},
			setting:        &v1.SailorSetting{},
			expectedStatus: http.StatusInternalServerError,
			checkResponse: func(t *testing.T, body []byte) {
				var resp ResponseMessage
				if err := json.Unmarshal(body, &resp); err != nil {
					t.Fatalf("failed to unmarshal response: %v", err)
				}
				if resp.Message != "error while getting sailor projects" {
					t.Errorf("unexpected message: %q", resp.Message)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockSail := &MockSail{}
			tc.setupMock(mockSail)

			sc := &SailorCore{
				SailorSail: mockSail,
				setting:    tc.setting,
				Log:        zaptest.NewLogger(t),
			}

			ctx := &fasthttp.RequestCtx{}
			sc.GetProjects(ctx)

			if ctx.Response.StatusCode() != tc.expectedStatus {
				t.Errorf("expected status %d, got %d", tc.expectedStatus, ctx.Response.StatusCode())
			}

			tc.checkResponse(t, ctx.Response.Body())
		})
	}
}
