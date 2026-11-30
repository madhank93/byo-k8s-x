package kube

import "testing"

func TestSweepable(t *testing.T) {
	cases := []struct {
		name     string
		svcNS    string
		labelled bool
		nsGone   bool
		want     bool
	}{
		{"own learner API", "bko-hpa-apiservice", false, false, true},
		{"own grader API", "bko-hpa-custom-metrics", true, false, true},
		{"other course, namespace live", "bko-helm-install", false, false, false},
		{"other course grader, namespace live", "bko-safe-apply-unlistable", true, false, false},
		{"other course, namespace gone", "bko-helm-install", false, true, true},
		{"other course grader, namespace gone", "bko-safe-apply-unlistable", true, true, true},
		{"cluster API outside stage namespaces", "kube-system", false, true, false},
		{"course name is only a prefix", "bko-hpax-stage", false, false, false},
	}
	for _, c := range cases {
		if got := sweepable(c.svcNS, c.labelled, "hpa", c.nsGone); got != c.want {
			t.Errorf("%s: sweepable(%q) = %v, want %v", c.name, c.svcNS, got, c.want)
		}
	}
}
