// Package tenantaccess removes the Roles and RoleBindings with which earlier releases let a tenant's user read the tenant pages.
//
// Up to 0.18.3 each page's Kyverno policy made the Role and the RoleBinding together with the widgets. Policies of their own make them now, under
// new names, so the old ones have no policy any more. The chart runs Remove after every upgrade.
package tenantaccess

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// The labels Kyverno puts on what a policy generates, and the labels of a tenant namespace.
const (
	labelManagedBy = "app.kubernetes.io/managed-by"
	labelPolicy    = "generate.kyverno.io/policy-name"
	labelTenant    = "krateo.io/tenant"
	labelUser      = "krateo.io/tenant-user"
	labelAccess    = "identity.krateo.io/access"
)

var (
	roles      = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}
	bindings   = schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}
	namespaces = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
)

// page is one tenant page: the name its Role and RoleBinding had and the policy that made them, their name now and the policy that makes them now.
type page struct{ Key, Old, Policy, New, Access string }

var pages = []page{
	{"page", "showback-page-reader", "showback-tenant-page", "showback-page-access", "showback-tenant-page-access"},
	{"costs", "showback-costs-reader", "showback-tenant-costs-page", "showback-costs-access", "showback-tenant-costs-access"},
	{"budgets", "showback-budgets-reader", "showback-tenant-budgets-page", "showback-budgets-access", "showback-tenant-budgets-access"},
}

// Options of a run. On lists the keys of the pages the release still has: for another page nothing takes the old objects' place. Settle is how
// long none may have been there before the run ends well (a Kyverno order that was already running can write one back).
type Options struct {
	On            []string
	Settle, Every time.Duration
	Log           *slog.Logger
}

// Remove deletes every old Role and RoleBinding that carries Kyverno's labels of the page's policy, never another object of the same name.
//
// In a namespace that keeps its access it waits for the new Role and RoleBinding first, so the user is never without the page. Where the user must
// have no access (the access label is "none", the namespace is no longer a tenant's or is going away) and for a page the release no longer has, it
// deletes at once. The RoleBinding goes before the Role. It returns nil when none has been there for Settle, and an error when ctx ends before that.
func Remove(ctx context.Context, dyn dynamic.Interface, o Options) error {
	on := map[string]bool{}
	for _, k := range o.On {
		if k = strings.TrimSpace(k); k == "" {
			continue
		}
		known := false
		for _, p := range pages {
			known = known || p.Key == k
		}
		if !known {
			return fmt.Errorf("unknown page %q", k)
		}
		on[k] = true
	}
	var noneSince time.Time
	var last []string // what the last whole look found
	for {
		left, err := pass(ctx, dyn, on, o.Log)
		if ctx.Err() == nil { // a look the deadline cut short may have missed some
			last = left
		}
		if err == nil && len(left) == 0 {
			if noneSince.IsZero() {
				noneSince = time.Now()
			}
			if time.Since(noneSince) >= o.Settle {
				return nil
			}
		} else {
			noneSince = time.Time{}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("old access objects may be left (%d: %s). They are deleted once their reason is gone: a missing Role or RoleBinding is made by Kyverno from the policy named here, so check that the policy is there and that Kyverno's background controller runs. Then run the upgrade again; delete nothing by hand: %w",
				len(last), names(last), errors.Join(err, ctx.Err()))
		case <-time.After(o.Every):
		}
	}
}

// names lists the first 20 of them.
func names(all []string) string {
	sort.Strings(all)
	if more := len(all) - 20; more > 0 {
		return strings.Join(all[:20], ", ") + fmt.Sprintf(" and %d more", more)
	}
	return strings.Join(all, ", ")
}

// pass looks once and deletes what may go. It returns what it found, deleted or not, with the reason for what has to wait: only a later look that
// finds nothing ends the run.
func pass(ctx context.Context, dyn dynamic.Interface, on map[string]bool, log *slog.Logger) ([]string, error) {
	var left []string
	var errs []error
	for _, p := range pages {
		found := map[string][]*unstructured.Unstructured{} // namespace -> its old objects, the RoleBinding first
		for _, gvr := range []schema.GroupVersionResource{bindings, roles} {
			l, err := dyn.Resource(gvr).List(ctx, metav1.ListOptions{FieldSelector: "metadata.name=" + p.Old})
			if err != nil {
				errs = append(errs, fmt.Errorf("listing %s %s: %w", gvr.Resource, p.Old, err))
				continue
			}
			for i := range l.Items {
				it := &l.Items[i]
				lb := it.GetLabels()
				if it.GetName() != p.Old || lb[labelManagedBy] != "kyverno" || lb[labelPolicy] != p.Policy {
					continue
				}
				found[it.GetNamespace()] = append(found[it.GetNamespace()], it)
			}
		}
		for ns, objs := range found {
			ok, why, err := mayGo(ctx, dyn, p, ns, on[p.Key])
			for _, it := range objs {
				name := ns + "/" + resourceOf(it).Resource + "/" + it.GetName()
				if !ok && why != "" {
					name += " (" + why + ")"
				}
				left = append(left, name)
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if !ok {
				continue
			}
			for _, it := range objs {
				gvr := resourceOf(it)
				uid := it.GetUID()
				err := dyn.Resource(gvr).Namespace(ns).Delete(ctx, it.GetName(), metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
				if apierrors.IsNotFound(err) || apierrors.IsConflict(err) { // gone, or another object by now: the next look decides
					continue
				}
				if err != nil {
					errs = append(errs, fmt.Errorf("deleting %s %s/%s: %w", gvr.Resource, ns, it.GetName(), err))
					break // the Role stays while its RoleBinding could not be deleted
				}
				log.Info("old access object deleted", slog.String("resource", gvr.Resource), slog.String("namespace", ns), slog.String("name", it.GetName()), slog.String("why", why))
			}
		}
	}
	return left, errors.Join(errs...)
}

func resourceOf(o *unstructured.Unstructured) schema.GroupVersionResource {
	if o.GetKind() == "RoleBinding" {
		return bindings
	}
	return roles
}

// mayGo says whether the old objects of page p in namespace ns can be deleted now, and why or why not.
func mayGo(ctx context.Context, dyn dynamic.Interface, p page, ns string, on bool) (bool, string, error) {
	if !on {
		return true, "the page is switched off", nil
	}
	n, err := dyn.Resource(namespaces).Get(ctx, ns, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, "", nil // the namespace took them along
	}
	if err != nil {
		return false, "", fmt.Errorf("reading namespace %s: %w", ns, err)
	}
	lb := n.GetLabels()
	switch {
	case lb[labelAccess] == "none":
		return true, "access is blocked", nil
	case lb[labelTenant] != "true" || lb[labelUser] == "" || n.GetDeletionTimestamp() != nil:
		return true, "not a tenant namespace any more", nil
	}
	for _, gvr := range []schema.GroupVersionResource{roles, bindings} {
		_, err := dyn.Resource(gvr).Namespace(ns).Get(ctx, p.New, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, fmt.Sprintf("waits for %s/%s/%s of the policy %s", ns, gvr.Resource, p.New, p.Access), nil // not yet
		}
		if err != nil {
			return false, "", fmt.Errorf("reading %s %s/%s: %w", gvr.Resource, ns, p.New, err)
		}
	}
	return true, "the new Role and RoleBinding are there", nil
}
