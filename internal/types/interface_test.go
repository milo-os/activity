package types

import (
	"strings"
	"testing"
)

func TestClassifyInterface(t *testing.T) {
	const human = "alice@example.com"
	const sa = "deployer@my-project.identity.miloapis.com"
	const chrome = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"

	cases := []struct {
		name       string
		username   string
		userAgent  string
		wantType   string
		wantClient string
	}{
		// Rule 1: controllers.
		{"control identity", "system:control@compute.datumapis.com", "compute-controller/v1", InterfaceController, "compute"},
		{"control identity, nested service", "system:control@email.notifications.miloapis.com", "", InterfaceController, "email.notifications"},
		{"named component", "system:processor@activity.miloapis.com", "Go-http-client/1.1", InterfaceController, "activity/processor"},
		{"control on another domain", "system:control@datum.net", "", InterfaceController, "datum.net"},
		{"kubernetes service account", "system:serviceaccount:kube-system:deployment-controller", "kube-controller-manager/v1.31.0", InterfaceController, "deployment-controller"},
		{"kubernetes component", "system:kube-controller-manager", "", InterfaceController, "kube-controller-manager"},
		{"node", "system:node:worker-1", "kubelet/v1.31.0", InterfaceController, "node"},
		{"controller with browser UA is still a controller", "system:control@networking.datumapis.com", "Mozilla/5.0", InterfaceController, "networking"},

		// Rule 2: Milo service accounts.
		{"service account", sa, "Go-http-client/1.1", InterfaceAPI, ClientServiceAccount},
		{"service account via datumctl", sa, "datumctl/v0.9.0 (darwin/arm64) kubernetes/abc", InterfaceAPI, ClientServiceAccount},
		{"service account, no UA", sa, "", InterfaceAPI, ClientServiceAccount},
		{"service account via terraform", sa, "Terraform/1.9.5 (+https://www.terraform.io) terraform-provider-datum/0.3.0", InterfaceTerraform, "terraform"},
		{"service account via terraform provider", sa, "terraform-provider-datum/0.3.0", InterfaceTerraform, "terraform"},
		{"service account via terraform on windows", sa, "terraform.exe/1", InterfaceTerraform, "terraform"},
		{"service account on staging domain", "ci@p.staging.identity.miloapis.com", "curl/8.4.0", InterfaceAPI, ClientServiceAccount},

		// Rule 3: MCP servers.
		{"datum-mcp", human, "datum-mcp/v0.0.0 (darwin/arm64) kubernetes/$Format", InterfaceMCP, "datum-mcp"},
		{"datum-network-mcp", human, "datum-network-mcp", InterfaceMCP, "datum-network-mcp"},
		{"compute-mcp", human, "compute-mcp/1.2.0", InterfaceMCP, "compute-mcp"},
		{"not quite datum-<x>-mcp", human, "datum--mcp", InterfaceAPI, "datum--mcp"},
		{"datum-mcp with its client", human, "datum-mcp/1.4.0 (darwin/arm64; client=claude-code/2.0)", InterfaceMCP, "datum-mcp"},
		{"datum-mcp on windows", human, "datum-mcp.exe/v0.0.0 (windows/amd64) kubernetes/$Format", InterfaceMCP, "datum-mcp"},
		{"activity's own MCP server", human, "datum-activity-mcp/v0.1.0 (linux/amd64)", InterfaceMCP, "datum-activity-mcp"},

		// Rule 4: CLIs.
		{"datumctl", human, "datumctl/v0.9.0 (darwin/arm64) kubernetes/abc", InterfaceCLI, "datumctl"},
		{"bare datumctl", human, "datumctl", InterfaceCLI, "datumctl"},
		{"datumctl plugin", human, "datumctl-alb", InterfaceCLI, "datumctl"},
		{"datumctl release", human, "datumctl/1.9.0 (darwin/arm64)", InterfaceCLI, "datumctl"},
		{"datumctl plugin release", human, "datumctl-dns/0.4.2 (linux/amd64)", InterfaceCLI, "datumctl"},
		{"datumctl on windows", human, "datumctl.exe/v0.0.0 (windows/amd64) kubernetes/$Format", InterfaceCLI, "datumctl"},
		{"datumctl plugin on windows", human, "datumctl-dns.EXE/0.4.2 (windows/amd64)", InterfaceCLI, "datumctl"},
		{"kubectl", human, "kubectl/v1.31.0 (linux/amd64) kubernetes/9edcffc", InterfaceCLI, "kubectl"},
		{"kubectl on windows", human, "kubectl.exe/v1.31.0 (windows/amd64) kubernetes/9edcffc", InterfaceCLI, "kubectl"},

		// Rule 5: Terraform.
		{"terraform", human, "Terraform/1.9.5 (+https://www.terraform.io) terraform-provider-datum/0.3.0", InterfaceTerraform, "terraform"},
		{"terraform provider", human, "terraform-provider-datum/dev", InterfaceTerraform, "terraform"},

		// Rule 6: Datum's portals, for a browser user.
		{"cloud portal for a browser", human, "datum-cloud-portal/2.7.1 " + chrome, InterfaceConsole, "datum-cloud-portal"},
		{"staff portal for a browser", human, "datum-staff-portal/2.7.1 " + chrome, InterfaceConsole, "datum-staff-portal"},
		{"cloud portal through the graphql gateway", human, "datum-cloud-portal/2.7.1 " + chrome + " graphql-gateway/v1.4.0", InterfaceConsole, "datum-cloud-portal"},
		{"cloud portal on its own", human, "datum-cloud-portal/2.7.1", InterfaceAPI, "datum-cloud-portal"},
		{"staff portal on its own", human, "datum-staff-portal/2.7.1", InterfaceAPI, "datum-staff-portal"},
		{"portal with another product", human, "datum-cloud-portal/2.7.1 node-fetch/3.3.2", InterfaceAPI, "datum-cloud-portal"},
		{"cloud portal on windows", human, "datum-cloud-portal.exe/2.7.1 " + chrome, InterfaceConsole, "datum-cloud-portal"},
		{"cloud portal, mixed case", human, "Datum-Cloud-Portal/2.7.1 " + chrome, InterfaceConsole, "datum-cloud-portal"},
		{"portal, browser token without a slash", human, "datum-cloud-portal/2.7.1 Mozilla", InterfaceAPI, "datum-cloud-portal"},
		{"portal, browser token without a version", human, "datum-cloud-portal/1 Mozilla/", InterfaceAPI, "datum-cloud-portal"},
		{"portal, browser token in a comment", human, "datum-cloud-portal/2.7.1 (compatible; Mozilla/5.0 like)", InterfaceAPI, "datum-cloud-portal"},
		{"portal, browser token in a nested comment", human, "datum-cloud-portal/2.7.1 (a (b) Mozilla/5.0 c)", InterfaceAPI, "datum-cloud-portal"},
		{"portal, browser token in an unclosed comment", human, "datum-cloud-portal/2.7.1 (linux/amd64 Mozilla/5.0", InterfaceAPI, "datum-cloud-portal"},
		{"portal, browser token glued to a comment", human, "datum-cloud-portal/2.7.1 (Mozilla/5.0)", InterfaceAPI, "datum-cloud-portal"},
		{"portal, browser token after a comment", human, "datum-cloud-portal/2.7.1 (linux/amd64) Mozilla/5.0", InterfaceConsole, "datum-cloud-portal"},
		// Comment detection is best effort: parentheses are counted per
		// token and escapes are not understood, so these two read as console.
		{"portal, escaped parenthesis in a comment", human, `datum-cloud-portal/1 (x\) Mozilla/5.0 )`, InterfaceConsole, "datum-cloud-portal"},
		{"portal, stray closing parenthesis", human, "datum-cloud-portal/1 ) Mozilla/5.0", InterfaceConsole, "datum-cloud-portal"},
		{"portal token is not first", human, "node-fetch/3.3.2 datum-cloud-portal/2.7.1 " + chrome, InterfaceAPI, "node-fetch"},
		{"another portal name", human, "datum-other-portal/1.0.0 " + chrome, InterfaceAPI, "datum-other-portal"},
		{"service account via the portal", sa, "datum-cloud-portal/2.7.1 " + chrome, InterfaceAPI, ClientServiceAccount},

		// Rule 7: browsers.
		{"chrome", human, chrome, InterfaceConsole, ""},
		{"chrome through the graphql gateway", human, chrome + " graphql-gateway/v1.4.0", InterfaceConsole, ""},
		{"mozilla with an empty version", human, "Mozilla/", InterfaceConsole, ""},
		{"firefox", human, "Mozilla/5.0 (X11; Linux x86_64; rv:131.0) Gecko/20100101 Firefox/131.0", InterfaceConsole, ""},

		// Rule 8: everything else. The assistant and the GraphQL gateway are
		// pinned here so that giving either its own interface type is a
		// deliberate change.
		{"assistant for a user", human, "datum-assistant/0.9.0 (linux/amd64)", InterfaceAPI, "datum-assistant"},
		{"assistant housekeeping", human, "datum-assistant-controller/0.9.0 (linux/amd64)", InterfaceAPI, "datum-assistant-controller"},
		{"graphql gateway on its own", human, "graphql-gateway/v1.4.0", InterfaceAPI, "graphql-gateway"},
		{"desktop app through the graphql gateway", human, "datum-desktop/1.2.0 (darwin) graphql-gateway/v1.4.0", InterfaceAPI, "datum-desktop"},
		{"client-go default", human, "activity/v0.0.0 (linux/amd64) kubernetes/$Format", InterfaceAPI, "activity"},
		{"client-go default on windows", human, "activity.exe/v0.0.0 (windows/amd64) kubernetes/$Format", InterfaceAPI, "activity"},
		{"go http client", human, "Go-http-client/1.1", InterfaceAPI, "go-http-client"},
		{"axios", human, "axios/1.6.8", InterfaceAPI, "axios"},
		{"curl", human, "curl/8.4.0", InterfaceAPI, "curl"},
		{"curl on windows", human, "curl.exe/8.7.1", InterfaceAPI, "curl"},
		{"nothing but .exe", human, ".exe/1", InterfaceAPI, ".exe"},
		{"empty", human, "", InterfaceUnknown, ""},
		{"whitespace", human, "   ", InterfaceUnknown, ""},
		{"garbage", human, "<script>alert(1)</script>", InterfaceAPI, "scriptalert1"},
		{"control characters", human, "\x00\x1b[31mevil", InterfaceAPI, "31mevil"},
		{"kubectl without version", human, "kubectl", InterfaceAPI, "kubectl"},
		{"mozilla without version", human, "Mozilla", InterfaceAPI, "mozilla"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotType, gotClient := ClassifyInterface(tc.username, tc.userAgent)
			if gotType != tc.wantType || gotClient != tc.wantClient {
				t.Errorf("ClassifyInterface(%q, %q) = (%q, %q), want (%q, %q)",
					tc.username, tc.userAgent, gotType, gotClient, tc.wantType, tc.wantClient)
			}
		})
	}
}

func TestClassifyInterface_ClientIsCapped(t *testing.T) {
	_, client := ClassifyInterface("alice@example.com", strings.Repeat("a", 500)+"/1.0")
	if len(client) != maxClientLength {
		t.Fatalf("len(client) = %d, want %d", len(client), maxClientLength)
	}
}

func TestIsMiloServiceAccount(t *testing.T) {
	for username, want := range map[string]bool{
		"deployer@my-project.identity.miloapis.com":          true,
		"Deployer@My-Project.IDENTITY.MILOAPIS.COM":          true,
		"ci@p.staging.identity.miloapis.com":                 true,
		"alice@example.com":                                  false,
		"alice@identity.miloapis.com":                        false, // no project label
		"system:serviceaccount:ns:sa":                        false,
		"identity.miloapis.com":                              false,
		"x@evil.com?.identity.miloapis.com.attacker.example": false,
	} {
		if got := IsMiloServiceAccount(username); got != want {
			t.Errorf("IsMiloServiceAccount(%q) = %v, want %v", username, got, want)
		}
	}
}
