package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"envkernel.io/kernel/api/v1alpha1"
)

func assertInputValidationFailed(t *testing.T, r *PathRunReconciler, c *memClient, run *v1alpha1.PathRun, wantReason string) {
	t.Helper()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("Reconcile returned unexpected error: %v", err)
	}
	var got v1alpha1.PathRun
	if err := c.Get(context.Background(), req.NamespacedName, &got); err != nil {
		t.Fatalf("get PathRun: %v", err)
	}
	if got.Status.Phase != v1alpha1.PathRunFailed {
		t.Fatalf("phase=%s want Failed (conditions=%+v)", got.Status.Phase, got.Status.Conditions)
	}
	if got.Status.CurrentStep != "InputValidation" {
		t.Fatalf("currentStep=%q want InputValidation", got.Status.CurrentStep)
	}
	if got.Status.WorkflowID != "" {
		t.Fatalf("workflowID=%q must remain empty on InputValidation failure", got.Status.WorkflowID)
	}
	if got.Status.EvidenceRef == nil {
		t.Fatal("expected EvidenceRef to be recorded on InputValidation failure")
	}
	foundReady := false
	for _, cond := range got.Status.Conditions {
		if cond.Type == "Ready" && cond.Status == "False" && cond.Reason == wantReason {
			foundReady = true
		}
	}
	if !foundReady {
		t.Fatalf("expected Ready=False Reason=%q, got conditions=%+v", wantReason, got.Status.Conditions)
	}
	var ev v1alpha1.EvidenceBundle
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: run.Namespace, Name: got.Status.EvidenceRef.Name}, &ev); err != nil {
		t.Fatalf("get EvidenceBundle: %v", err)
	}
	foundEv := false
	for _, cond := range ev.Status.Conditions {
		if cond.Reason == wantReason {
			foundEv = true
		}
	}
	if !foundEv {
		t.Fatalf("expected EvidenceBundle condition Reason=%q, got %+v", wantReason, ev.Status.Conditions)
	}
}

func TestEmptyAllowedInputsRejectsAllNonEmptyInputs(t *testing.T) {
	scheme := newTestScheme(t)
	objs := baseToolGrantTestObjects()
	grant := validTestToolGrant()

	// Empty inputs pass when AllowedInputs is empty.
	okRun := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-empty-ok", Namespace: "payment-prod", UID: "uid-empty-ok"},
		Spec:       validSpec(),
	}
	c := newMemClient(scheme, append(objs, grant, okRun)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	if _, err := r.resolveRefs(context.Background(), okRun); err != nil {
		t.Fatalf("empty inputs must pass with empty AllowedInputs: %v", err)
	}

	// Non-empty valid-looking input fails closed with InputValidation/InputKeyNotAllowed.
	badSpec := validSpec()
	badSpec.Inputs = map[string]string{"incidentID": "inc-1"}
	badRun := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-empty-reject", Namespace: "payment-prod", UID: "uid-empty-reject"},
		Spec:       badSpec,
	}
	c2 := newMemClient(scheme, append(objs, grant, badRun)...)
	r2 := &PathRunReconciler{Client: c2, Scheme: scheme}
	assertInputValidationFailed(t, r2, c2, badRun, "InputKeyNotAllowed")
}

func TestAllowedInputsPermitsDeclaredAndRejectsUnknown(t *testing.T) {
	scheme := newTestScheme(t)
	objs := baseToolGrantTestObjects()
	maxKey := "a" + strings.Repeat("b", 63) // 64 chars
	objs[0].(*v1alpha1.GoldenPath).Spec.AllowedInputs = []string{"incidentID", "change_ticket-1", maxKey}
	grant := validTestToolGrant()

	okSpec := validSpec()
	okSpec.Inputs = map[string]string{
		"incidentID":      "inc-42",
		"change_ticket-1": "CHG-100",
		maxKey:            "ok",
	}
	okRun := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "run-allow-ok",
			Namespace:   "payment-prod",
			UID:         "uid-allow-ok",
			Annotations: map[string]string{submittedByAnnotation: "alice"},
		},
		Spec: okSpec,
	}
	c := newMemClient(scheme, append(objs, grant, okRun)...)
	r := &PathRunReconciler{Client: c, Scheme: scheme}
	resolved, err := r.resolveRefs(context.Background(), okRun)
	if err != nil {
		t.Fatalf("declared allowedInputs should pass: %v", err)
	}
	in, err := r.buildWorkflowInput(okRun, resolved, "prod")
	if err != nil {
		t.Fatalf("buildWorkflowInput failed: %v", err)
	}
	if in.Params["incidentID"] != "inc-42" || in.Params["change_ticket-1"] != "CHG-100" || in.Params[maxKey] != "ok" {
		t.Fatalf("expected declared params preserved, got %+v", in.Params)
	}

	// Undeclared key fails closed with InputKeyNotAllowed + EvidenceBundle + empty WorkflowID.
	unkSpec := validSpec()
	unkSpec.Inputs = map[string]string{"incidentID": "inc-42", "extraKey": "nope"}
	unkRun := &v1alpha1.PathRun{
		ObjectMeta: metav1.ObjectMeta{Name: "run-allow-unk", Namespace: "payment-prod", UID: "uid-allow-unk"},
		Spec:       unkSpec,
	}
	c2 := newMemClient(scheme, append(objs, grant, unkRun)...)
	r2 := &PathRunReconciler{Client: c2, Scheme: scheme}
	assertInputValidationFailed(t, r2, c2, unkRun, "InputKeyNotAllowed")
}

func TestInputsBypassMatrixRejected(t *testing.T) {
	tooMany := map[string]string{}
	for i := 0; i < 17; i++ {
		tooMany[fmt.Sprintf("k%d", i)] = "v"
	}
	exactly16 := map[string]string{}
	for i := 0; i < 16; i++ {
		exactly16[fmt.Sprintf("k%d", i)] = "v"
	}
	overTotal := map[string]string{}
	for i := 0; i < 8; i++ {
		overTotal[fmt.Sprintf("k%d", i)] = strings.Repeat("a", 1024)
	}
	overTotal["k8"] = "x" // 8193 bytes total
	exactTotal := map[string]string{}
	for i := 0; i < 8; i++ {
		exactTotal[fmt.Sprintf("k%d", i)] = strings.Repeat("a", 1024)
	}
	exactTotalKeys := make([]string, 0, 8)
	for i := 0; i < 8; i++ {
		exactTotalKeys = append(exactTotalKeys, fmt.Sprintf("k%d", i))
	}
	exactly16Keys := make([]string, 0, 16)
	for i := 0; i < 16; i++ {
		exactly16Keys = append(exactly16Keys, fmt.Sprintf("k%d", i))
	}

	// Boundary accepts.
	if err := ValidatePathRunInputs(exactly16, exactly16Keys); err != nil {
		t.Fatalf("16 valid keys should pass: %v", err)
	}
	if err := ValidatePathRunInputs(exactTotal, exactTotalKeys); err != nil {
		t.Fatalf("8192 total bytes should pass: %v", err)
	}
	if err := ValidatePathRunInputs(map[string]string{"incidentID": strings.Repeat("a", 1024)}, []string{"incidentID"}); err != nil {
		t.Fatalf("1024-byte value should pass: %v", err)
	}
	if err := ValidatePathRunInputs(map[string]string{"incidentID": "工单-42"}, []string{"incidentID"}); err != nil {
		t.Fatalf("printable UTF-8 value should pass: %v", err)
	}

	cases := []struct {
		name   string
		inputs map[string]string
	}{
		{"ModelEndpoint", map[string]string{"ModelEndpoint": "http://evil"}},
		{"ContextContent", map[string]string{"ContextContent": "evil"}},
		{"TARGETDIR", map[string]string{"TARGETDIR": "/etc"}},
		{"ToolTaskQueue", map[string]string{"ToolTaskQueue": "q"}},
		{"modelendpoint", map[string]string{"modelendpoint": "http://evil"}},
		{"contextcontent", map[string]string{"contextcontent": "evil"}},
		{"targetdir", map[string]string{"targetdir": "/etc"}},
		{"verifyThreshold", map[string]string{"verifyThreshold": "999"}},
		{"VerifyThreshold", map[string]string{"VerifyThreshold": "999"}},
		{"VERIFYTHRESHOLD", map[string]string{"VERIFYTHRESHOLD": "999"}},
		{"leading space", map[string]string{" incidentID": "1"}},
		{"trailing space", map[string]string{"incidentID ": "1"}},
		{"unicode latin", map[string]string{"incidént": "1"}},
		{"unicode cjk", map[string]string{"参数": "1"}},
		{"verify dot prefix", map[string]string{"verify.x": "1"}},
		{"metrics dot prefix", map[string]string{"metrics.x": "1"}},
		{"Verify dot prefix", map[string]string{"Verify.x": "1"}},
		{"METRICS dot prefix", map[string]string{"METRICS.url": "1"}},
		{"generic dot", map[string]string{"foo.bar": "1"}},
		{"empty key", map[string]string{"": "1"}},
		{"digit start", map[string]string{"1abc": "1"}},
		{"underscore start", map[string]string{"_abc": "1"}},
		{"dash start", map[string]string{"-abc": "1"}},
		{"65 char key", map[string]string{"a" + strings.Repeat("b", 64): "1"}},
		{"empty value", map[string]string{"incidentID": ""}},
		{"17 keys", tooMany},
		{"1025B ascii", map[string]string{"incidentID": strings.Repeat("a", 1025)}},
		{"1026B utf8", map[string]string{"incidentID": strings.Repeat("中", 342)}},
		{"ctrl nul", map[string]string{"incidentID": "a\x00b"}},
		{"ctrl tab", map[string]string{"incidentID": "a\tb"}},
		{"ctrl lf", map[string]string{"incidentID": "a\nb"}},
		{"ctrl cr", map[string]string{"incidentID": "a\rb"}},
		{"ctrl us", map[string]string{"incidentID": "a\x1fb"}},
		{"ctrl del", map[string]string{"incidentID": "a\x7fb"}},
		{"total 8193B", overTotal},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := validSpec()
			spec.Inputs = tc.inputs
			if err := ValidatePathRunSpec(spec); err == nil {
				t.Fatalf("ValidatePathRunSpec unexpectedly accepted %s: %+v", tc.name, tc.inputs)
			}
			if err := ValidatePathRunInputs(tc.inputs, []string{"incidentID"}); err == nil {
				t.Fatalf("ValidatePathRunInputs unexpectedly accepted %s: %+v", tc.name, tc.inputs)
			}
		})
	}
}

func TestValidateGoldenPathAllowedInputs(t *testing.T) {
	if err := ValidateGoldenPathAllowedInputs(nil); err != nil {
		t.Fatalf("nil allowedInputs should pass: %v", err)
	}
	if err := ValidateGoldenPathAllowedInputs([]string{"incidentID", "ticket_ref-1"}); err != nil {
		t.Fatalf("valid allowedInputs should pass: %v", err)
	}

	badLists := []struct {
		name string
		list []string
	}{
		{"reserved exact", []string{"toolTaskQueue"}},
		{"reserved lower", []string{"modelendpoint"}},
		{"reserved upper", []string{"TARGETDIR"}},
		{"reserved verifyThreshold", []string{"verifyThreshold"}},
		{"reserved verify prefix", []string{"verify.x"}},
		{"reserved metrics prefix", []string{"metrics.x"}},
		{"duplicate exact", []string{"incidentID", "incidentID"}},
		{"duplicate case-folded", []string{"incidentID", "incidentid"}},
		{"empty key", []string{""}},
		{"uppercase start", []string{"BadKey"}},
		{"leading space", []string{" bad"}},
		{"unicode", []string{"incidént"}},
		{"dot", []string{"a.b"}},
		{"65 char key", []string{"a" + strings.Repeat("b", 64)}},
	}
	for _, tc := range badLists {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateGoldenPathAllowedInputs(tc.list)
			if err == nil {
				t.Fatalf("expected error for allowedInputs=%v", tc.list)
			}
			scheme := newTestScheme(t)
			objs := baseToolGrantTestObjects()
			objs[0].(*v1alpha1.GoldenPath).Spec.AllowedInputs = tc.list
			grant := validTestToolGrant()
			run := &v1alpha1.PathRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run-bad-allowed", Namespace: "payment-prod", UID: "uid-bad-allowed"},
				Spec:       validSpec(),
			}
			c := newMemClient(scheme, append(objs, grant, run)...)
			r := &PathRunReconciler{Client: c, Scheme: scheme}
			assertInputValidationFailed(t, r, c, run, "AllowedInputsInvalid")
		})
	}
}

func TestBuildWorkflowInputScrubsInDepthEvenIfAllowed(t *testing.T) {
	run, resolved := resolvedFixture()
	resolved.Path.Spec.AllowedInputs = []string{
		"incidentID",
		"modelEndpoint",
		"ModelEndpoint",
		"ContextContent",
		"TARGETDIR",
		"verifyThreshold",
		"Verify.x",
		"METRICS.x",
	}
	run.Spec.Inputs = map[string]string{
		"incidentID":      "inc-9",
		"unallowedKey":    "should-drop",
		"modelEndpoint":   "http://evil",
		"ModelEndpoint":   "http://evil",
		"ContextContent":  "evil",
		"TARGETDIR":       "/etc",
		"verifyThreshold": "999",
		"Verify.x":        "1",
		"METRICS.x":       "1",
	}
	r := &PathRunReconciler{AllowMissingSubmittedByForTests: true}
	in, err := r.buildWorkflowInput(run, resolved, "prod")
	if err != nil {
		t.Fatalf("buildWorkflowInput failed: %v", err)
	}
	if len(in.Params) != 1 || in.Params["incidentID"] != "inc-9" {
		t.Fatalf("expected only incidentID preserved, got %+v", in.Params)
	}
}

func TestDigestChangesWithAllowedInputs(t *testing.T) {
	_, resolved := resolvedFixture()
	d1 := computeLockedDigests(resolved).GoldenPathDigest
	resolved.Path.Spec.AllowedInputs = []string{"incidentID"}
	d2 := computeLockedDigests(resolved).GoldenPathDigest
	if d1 == d2 {
		t.Fatalf("expected GoldenPathDigest to change when AllowedInputs changes, both=%s", d1)
	}
}
