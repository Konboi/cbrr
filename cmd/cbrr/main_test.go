package main

import "testing"

func TestWorkflowUnmarshal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		json string
		want string
	}{
		{"object", `{"name":"CodeBuild"}`, "CodeBuild"},
		{"string", `"CodeBuild"`, "CodeBuild"},
		{"array", `["CodeBuild","Extra"]`, "CodeBuild"},
		{"null", `null`, ""},
		{"empty", `""`, ""},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var wf ghWorkflow
			if err := wf.UnmarshalJSON([]byte(tc.json)); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if wf.Name != tc.want {
				t.Fatalf("expected %q, got %q", tc.want, wf.Name)
			}
		})
	}
}
