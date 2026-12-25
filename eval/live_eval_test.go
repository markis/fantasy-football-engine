//go:build eval

package eval

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func TestLiveMCPContractSuite(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)

	endpoint := ResolveEndpoint(ctx, "")
	token := ResolveAuthToken("")
	client := NewClient(endpoint, token, 45*time.Second)

	contractRep, err := RunContractSuite(ctx, client, &ContractOptions{
		Budgets: DefaultBudgets(),
	})
	if err != nil {
		t.Fatalf("RunContractSuite(%s) failed: %v", client.Endpoint(), err)
	}

	fullReport := &Report{
		Mode:              "contract",
		Timestamp:         time.Now().UTC(),
		Endpoint:          client.Endpoint(),
		ServerInfoVersion: contractRep.ServerInfoVersion,
		EngineVersion:     ResolveEngineVersion("", contractRep.ServerInfoVersion),
		Contract:          contractRep,
	}

	var buf bytes.Buffer
	if writeErr := WriteScorecard(&buf, fullReport); writeErr == nil {
		t.Log(buf.String())
	}

	for i := range contractRep.Checks {
		chk := contractRep.Checks[i]
		t.Run(chk.ID, func(t *testing.T) {
			t.Parallel()
			switch chk.Status {
			case StatusSkip:
				t.Skip(chk.Message)
			case StatusFail, StatusError:
				t.Errorf("%s\nDetails: %v", chk.Message, chk.Details)
			case StatusWarn:
				t.Logf("WARN: %s (%v)", chk.Message, chk.Details)
			case StatusPass:
				t.Logf("PASS: %s", chk.Message)
			}
		})
	}
}
