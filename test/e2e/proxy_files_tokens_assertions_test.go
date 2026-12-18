package e2e

import (
	"strings"
	"testing"

	. "github.com/onsi/gomega"
)

func TestFilesTokenConfig(t *testing.T) {
	// Independent rendered output, including all twelve application paths.
	const application = `filter_chains:
  - name: a
    filters:
      - name: first
        filter: static_response
        status: 200
        body: /var/run/praxis/filter-chains/a/files/fixture/settings/routes
        conditions:
          - when: {path: /first}
        headers:
          - {name: x-credential-file, value: /var/run/praxis/filter-chains/a/files/fixture/credentials/primary}
          - {name: x-token-file, value: /var/run/praxis/service-account-tokens/backend/token}
      - name: second
        filter: static_response
        status: 200
        body: /var/run/praxis/filter-chains/a/files/fixture/settings/limits
        headers:
          - {name: x-credential-file, value: /var/run/praxis/filter-chains/a/files/fixture/signing/key}
          - {name: x-token-file, value: /var/run/praxis/service-account-tokens/audit/token}
  - name: b
    filters:
      - name: first
        filter: static_response
        status: 200
        body: /var/run/praxis/filter-chains/b/files/fixture/templates
        conditions:
          - when: {path: /first}
        headers:
          - {name: x-credential-file, value: /var/run/praxis/filter-chains/b/files/fixture/credentials/secondary}
          - {name: x-token-file, value: /var/run/praxis/service-account-tokens/backend/token}
      - name: second
        filter: static_response
        status: 200
        body: /var/run/praxis/filter-chains/b/files/fixture/settings/routes
        headers:
          - {name: x-credential-file, value: /var/run/praxis/filter-chains/b/files/fixture/signing/key}
          - {name: x-token-file, value: /var/run/praxis/service-account-tokens/audit/token}
`
	const readiness = `  - name: readiness
    filters:
      - {filter: static_response, status: 200}
`
	chainB := strings.Index(application, "  - name: b")
	tests := []struct {
		name     string
		document string
		valid    bool
	}{
		{name: "application chains", document: application, valid: true},
		{name: "dedicated IPv6 readiness chain", document: application + readiness, valid: true},
		{name: "missing application chain", document: application[:chainB] + readiness},
		{name: "duplicate application chain", document: application + application[chainB:] + readiness},
		{name: "wrong file path with readiness", document: strings.Replace(application, "templates", "wrong", 1) + readiness},
		{
			name:     "wrong token path with readiness",
			document: strings.Replace(application, "backend/token", "wrong/token", 1) + readiness,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var failures []string
			gom := NewGomega(func(message string, _ ...int) {
				failures = append(failures, message)
			})
			if tt.valid {
				gom = NewWithT(t)
			}
			filesTokenConfig(gom, tt.document, "fixture", filesTokenExpectations{
				credentialSource: "credentials", templateSource: "templates",
			})
			if !tt.valid && len(failures) == 0 {
				t.Fatal("invalid application config accepted")
			}
		})
	}
}
