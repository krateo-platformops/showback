package tenantaccess

import (
	"context"
	"io"
	"log/slog"
	"sort"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func obj(api, kind, ns, name string, labels map[string]any) *unstructured.Unstructured {
	m := map[string]any{"name": name, "labels": labels, "uid": kind + "/" + ns + "/" + name}
	if ns != "" {
		m["namespace"] = ns
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": api, "kind": kind, "metadata": m}}
}

const rbac = "rbac.authorization.k8s.io/v1"

func tenantNS(name string, more map[string]any) runtime.Object {
	l := map[string]any{labelTenant: "true", labelUser: name}
	for k, v := range more {
		l[k] = v
	}
	return obj("v1", "Namespace", "", name, l)
}

// pair is a Role and a RoleBinding of one name; policy "" leaves Kyverno's labels out.
func pair(ns, name, policy string) []runtime.Object {
	l := map[string]any{}
	if policy != "" {
		l = map[string]any{labelManagedBy: "kyverno", labelPolicy: policy}
	}
	return []runtime.Object{obj(rbac, "Role", ns, name, l), obj(rbac, "RoleBinding", ns, name, l)}
}

func client(objs ...runtime.Object) *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{roles: "RoleList", bindings: "RoleBindingList", namespaces: "NamespaceList"}, objs...)
}

func have(t *testing.T, d *dynfake.FakeDynamicClient) string {
	t.Helper()
	var out []string
	for _, gvr := range []schema.GroupVersionResource{roles, bindings} {
		l, err := d.Resource(gvr).List(context.Background(), metav1.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range l.Items {
			out = append(out, i.GetKind()+":"+i.GetNamespace()+"/"+i.GetName())
		}
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func run(d *dynfake.FakeDynamicClient, limit time.Duration, on ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return Remove(ctx, d, Options{On: on, Settle: 100 * time.Millisecond, Every: time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

func all(groups ...[]runtime.Object) (out []runtime.Object) {
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

func TestWhereTheNewObjectsAreThereTheOldOnesGo(t *testing.T) {
	d := client(all([]runtime.Object{tenantNS("a", nil)}, pair("a", "showback-costs-reader", "showback-tenant-costs-page"), pair("a", "showback-costs-access", "showback-tenant-costs-access"))...)
	if err := run(d, 5*time.Second, "page", "costs"); err != nil {
		t.Fatal(err)
	}
	if got := have(t, d); got != "Role:a/showback-costs-access RoleBinding:a/showback-costs-access" {
		t.Errorf("left: %s", got)
	}
	// the RoleBinding goes first, and each deletion names the object it read
	var order []string
	for _, a := range d.Actions() {
		if del, ok := a.(k8stesting.DeleteActionImpl); ok {
			order = append(order, del.GetResource().Resource)
			if p := del.DeleteOptions.Preconditions; p == nil || p.UID == nil || *p.UID == types.UID("") {
				t.Errorf("deletion of %s without the UID", del.GetName())
			}
		}
	}
	if strings.Join(order, ",") != "rolebindings,roles" {
		t.Errorf("order of deletion: %v", order)
	}
}

// A user must never be without the page: while one of the two new objects is missing nothing is deleted, and the run does not end well.
func TestNothingGoesWhileANewObjectIsMissing(t *testing.T) {
	for name, half := range map[string][]runtime.Object{"both": nil, "the RoleBinding": pair("a", "showback-page-access", "p")[:1], "the Role": pair("a", "showback-page-access", "p")[1:]} {
		missing := "a/roles/showback-page-access"
		if name == "the RoleBinding" {
			missing = "a/rolebindings/showback-page-access"
		}
		old := pair("a", "showback-page-reader", "showback-tenant-page")
		d := client(all([]runtime.Object{tenantNS("a", nil)}, old, half)...)
		err := run(d, 60*time.Millisecond, "page")
		if err == nil || !strings.Contains(err.Error(), "a/roles/showback-page-reader") {
			t.Errorf("missing %s: the run must fail and name what is left, got %v", name, err)
		}
		// whoever reads the log must see what it waited for and what to do
		for _, want := range []string{"waits for " + missing + " of the policy showback-tenant-page-access", "run the upgrade again"} {
			if err != nil && !strings.Contains(err.Error(), want) {
				t.Errorf("missing %s: %q is not in: %v", name, want, err)
			}
		}
		if got := have(t, d); !strings.Contains(got, "Role:a/showback-page-reader") || !strings.Contains(got, "RoleBinding:a/showback-page-reader") {
			t.Errorf("missing %s: an old object was deleted: %s", name, got)
		}
	}
}

// A look that the deadline cuts short finds nothing more: the message must still name what the look before it found. Of many it names 20.
func TestTheMessageNamesWhatIsLeftWhenTimeRunsOutDuringALook(t *testing.T) {
	objs := []runtime.Object{}
	for i := range 15 {
		n := "t" + string(rune('a'+i))
		objs = append(objs, all([]runtime.Object{tenantNS(n, nil)}, pair(n, "showback-page-reader", "showback-tenant-page"))...)
	}
	d := client(objs...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	looks := 0
	d.PrependReactor("list", "rolebindings", func(k8stesting.Action) (bool, runtime.Object, error) {
		if looks++; looks > 3 { // three lists a look
			cancel()
			return true, nil, context.Canceled
		}
		return false, nil, nil
	})
	d.PrependReactor("list", "roles", func(k8stesting.Action) (bool, runtime.Object, error) { return ctx.Err() != nil, nil, ctx.Err() })
	err := Remove(ctx, d, Options{On: []string{"page"}, Settle: time.Minute, Every: time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err == nil || !strings.Contains(err.Error(), "(30: ta/rolebindings/showback-page-reader") || !strings.Contains(err.Error(), "and 10 more)") {
		t.Errorf("got %v", err)
	}
}

func TestWhereThereMustBeNoAccessTheOldOnesGoAtOnce(t *testing.T) {
	gone := tenantNS("gone", nil).(*unstructured.Unstructured)
	now := metav1.Now()
	gone.SetDeletionTimestamp(&now)
	gone.SetFinalizers([]string{"x"})
	d := client(all([]runtime.Object{tenantNS("blocked", map[string]any{labelAccess: "none"}), obj("v1", "Namespace", "", "left", map[string]any{labelUser: "left"}),
		obj("v1", "Namespace", "", "nouser", map[string]any{labelTenant: "true"}), gone},
		pair("blocked", "showback-page-reader", "showback-tenant-page"), pair("left", "showback-page-reader", "showback-tenant-page"),
		pair("nouser", "showback-page-reader", "showback-tenant-page"), pair("gone", "showback-page-reader", "showback-tenant-page"))...)
	if err := run(d, 5*time.Second, "page"); err != nil {
		t.Fatal(err)
	}
	if got := have(t, d); got != "" {
		t.Errorf("left: %s", got)
	}
}

// Only the exact value "none" blocks: another value keeps the access, so the old objects wait for the new ones.
func TestAnotherValueOfTheAccessLabelDoesNotBlock(t *testing.T) {
	d := client(all([]runtime.Object{tenantNS("a", map[string]any{labelAccess: "None"})}, pair("a", "showback-page-reader", "showback-tenant-page"))...)
	if err := run(d, 60*time.Millisecond, "page"); err == nil {
		t.Error("the old objects must wait")
	}
}

func TestAPageThatIsOffLeavesNothing(t *testing.T) {
	d := client(all([]runtime.Object{tenantNS("a", nil)}, pair("a", "showback-budgets-reader", "showback-tenant-budgets-page"))...)
	if err := run(d, 5*time.Second, "page", "costs"); err != nil {
		t.Fatal(err)
	}
	if got := have(t, d); got != "" {
		t.Errorf("left: %s", got)
	}
}

// The same names without Kyverno's labels, or with another policy's, are somebody else's.
func TestObjectsOfSomebodyElseStay(t *testing.T) {
	other := pair("b", "showback-costs-reader", "another-policy")
	d := client(all([]runtime.Object{tenantNS("a", nil), tenantNS("b", nil)}, pair("a", "showback-costs-reader", ""), other,
		pair("a", "showback-costs-access", "x"), pair("b", "showback-costs-access", "x"))...)
	before := have(t, d)
	if err := run(d, 5*time.Second, "page", "costs", "budgets"); err != nil {
		t.Fatal(err)
	}
	if got := have(t, d); got != before {
		t.Errorf("before %s, after %s", before, got)
	}
}

// An order that was already running writes one back: it is deleted again, and the run ends only after that.
func TestWhatComesBackIsDeletedAgain(t *testing.T) {
	d := client(all([]runtime.Object{tenantNS("a", nil)}, pair("a", "showback-page-reader", "showback-tenant-page"), pair("a", "showback-page-access", "p"))...)
	back := 0
	d.PrependReactor("delete", "roles", func(k8stesting.Action) (bool, runtime.Object, error) {
		if back++; back == 1 {
			go func() {
				time.Sleep(5 * time.Millisecond)
				_, _ = d.Resource(bindings).Namespace("a").Create(context.Background(), pair("a", "showback-page-reader", "showback-tenant-page")[1].(*unstructured.Unstructured), metav1.CreateOptions{})
			}()
		}
		return false, nil, nil
	})
	if err := run(d, 5*time.Second, "page"); err != nil {
		t.Fatal(err)
	}
	if got := have(t, d); got != "Role:a/showback-page-access RoleBinding:a/showback-page-access" {
		t.Errorf("left: %s", got)
	}
}

func TestAFailedReadIsNotNothingLeft(t *testing.T) {
	d := client(tenantNS("a", nil))
	d.PrependReactor("list", "rolebindings", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, context.DeadlineExceeded })
	if err := run(d, 60*time.Millisecond, "page"); err == nil {
		t.Error("a list that fails must not end the run well")
	}
	if err := run(client(), time.Second, "pages"); err == nil {
		t.Error("an unknown page must be refused")
	}
}
