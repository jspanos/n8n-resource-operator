package v1alpha1

import (
	"encoding/json"
	"strings"
	"testing"
)

// The CRD defaults spec.active to true. If the operator's own r.Update leaves the
// field out when it is false, the API server applies that default and turns the
// workflow on. So a false value must always be serialized.
func TestSpecActiveFalseIsSerialized(t *testing.T) {
	b, err := json.Marshal(N8nWorkflowSpec{Active: false})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"active":false`) {
		t.Fatalf(`spec JSON lacks "active":false: %s`, b)
	}
}
