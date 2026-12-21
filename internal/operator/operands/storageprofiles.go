// SPDX-License-Identifier: Apache-2.0

package operands

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"kubusan.io/kubusan/internal/common/config"
)

const (
	// cdiAPIGroupVersion and cdiStorageProfileResource gate the whole
	// feature (issue #570): with OpenShift Virtualization not installed
	// the cluster serves no cdi.kubevirt.io API at all, and the pass
	// must skip silently — the same resourcePresent idiom as every
	// gated operand.
	cdiAPIGroupVersion        = "cdi.kubevirt.io/v1beta1"
	cdiStorageProfileResource = "storageprofiles"

	// defaultVolumeMode is Kubernetes' own default for a claim that
	// omits volumeMode; CDI's profile defaulting treats an empty
	// entry volumeMode the same way, so an admin entry without the
	// field is the SAME combination as an explicit "Filesystem" one —
	// normalising here is what keeps the merge idempotent against
	// hand-written entries.
	defaultVolumeMode = "Filesystem"
	blockVolumeMode   = "Block"
)

// claimPropertySet is one (accessModes, volumeMode) combination this
// driver serves.  accessModes is a SET (Kubernetes reads a claim's
// mode list conjunctively, so order carries no meaning) and the key
// for "does the live profile already declare this combination?".
type claimPropertySet struct {
	accessModes []string
	volumeMode  string
}

// kubusanClaimPropertySets — the four combinations the KubuSAN driver
// actually serves, RWO/RWX × Block/Filesystem, in the canonical order
// the operator pins (issue #570).
//
// The order is load-bearing, not cosmetic: CDI hands a DataVolume
// that declares neither accessModes nor volumeMode the profile's
// FIRST set whole (the golden-image DataImportCron fleet ships
// exactly that way, which is the bug this file fixes).  Product
// decision for #570: VM creation must default to ReadWriteMany/Block
// — the multi-node shared-Block data path live migration needs
// (docs/12) and the virtualization default docs/1 Step 3 already
// teaches — so ReadWriteMany/Block is entry 0 and stays entry 0: the
// ensure step re-pins our four entries to this order on every pass
// (see ensureCdiStorageProfiles for what it must never do instead).
//
// It also deliberately includes RWX/Filesystem, unlike docs/1's older
// three-set manual patch.  That is not a support claim (a shared
// Filesystem volume is still refused at creation, naming the reason):
// the profile governs DataVolume DEFAULTING and MATCHING, so an entry
// only decides whether CDI lets a DV through to the driver at all.
// Omitting it left DVs that explicitly request RWX/Filesystem stuck
// at ErrClaimNotValid with no driver ever seen; with it they reach
// the driver's own clear refusal.
var kubusanClaimPropertySets = []claimPropertySet{
	{accessModes: []string{"ReadWriteMany"}, volumeMode: blockVolumeMode},
	{accessModes: []string{"ReadWriteOnce"}, volumeMode: blockVolumeMode},
	{accessModes: []string{"ReadWriteMany"}, volumeMode: defaultVolumeMode},
	{accessModes: []string{"ReadWriteOnce"}, volumeMode: defaultVolumeMode},
}

// key identifies the combination an entry declares.  Entry fields
// beyond these two (per-entry cloneStrategy, vendors, the newer
// volumeModeAccessModes) are the administrator's or CDI's business;
// the merge never reads and never rewrites them.
func (s claimPropertySet) key() string {
	modes := make([]string, 0, len(s.accessModes))
	seen := make(map[string]bool, len(s.accessModes))
	for _, m := range s.accessModes {
		if m != "" && !seen[m] {
			seen[m] = true
			modes = append(modes, m)
		}
	}
	sort.Strings(modes)
	mode := s.volumeMode
	if mode == "" {
		mode = defaultVolumeMode
	}
	return mode + "|" + strings.Join(modes, ",")
}

// StorageProfiles (issue #570) are CDI's cluster-scoped objects, one
// per StorageClass, named after it.  get/list/watch read the live
// state, create covers a fresh install where the operator's class
// predates CDI's own auto-creation, and patch is the only write verb:
// the merge only ever adds or reorders claimPropertySets entries, so
// update (a full replacement) is not needed — and no delete verb
// exists here at all, because profiles stay CDI's objects (see
// ensureCdiStorageProfiles for why the operator must not own their
// lifecycle).
//
// The grant is deliberately NOT a kubebuilder marker: markers land in
// kubusan-manager-role, which is bound to the node-controller-manager
// service account as well, and the node identity must not hold
// create/patch on a cluster-wide virtualization resource it never
// touches.  The rule is hand-pinned with the storageclasses rules in
// deploy/kubernetes/rbac/operand_bootstrap.yaml — the operand
// reconciler's own role, bound to cluster-controller-manager only
// (same placement as the class declaration feed above).

// profileChange reports what one ensure step did to one profile, for
// the pass's log lines: at most one of created/added/reordered is set
// by a write, and the zero value is the idempotent steady state —
// read, nothing to change, no write issued at all (a converged
// cluster costs reads only, same contract as apply()'s no-op skip,
// issue #326).
type profileChange struct {
	created   bool
	added     int
	reordered bool
}

// ensureCdiStorageProfiles converges the CDI StorageProfile of every
// StorageClass the KubuSAN driver serves (issue #570).
//
// The problem: with OpenShift Virtualization installed, CDI
// auto-creates a StorageProfile for every StorageClass whose
// provisioner it does not recognise — with an EMPTY spec and status
// reason UnrecognizedProvisioner.  Golden-image DataVolumes (the
// DataImportCron fleet in openshift-virtualization-os-images) ship
// without accessModes and volumeMode on purpose and resolve both from
// the profile, so an empty profile fails every import with
// ErrClaimNotValid and no importer pod is ever created: a fresh
// KubuSAN + OpenShift Virtualization install cannot import a single
// boot source.  The operator renders the classes; the profile is the
// half of their virtualization contract nobody maintained.
//
// Why a provisioner-scoped List instead of the CR or ConfigMap feed:
// the classes this bug bites are created through every path the
// product offers — the console wizard (which names the pair
// <resource>-thin/<resource>-linear client-side), the
// kubusan-storageclasses ConfigMap, and docs/1's handwork.  None of
// those name the classes on the CR, and only the StorageClass itself
// is the ground truth of what the driver serves; the provisioner
// match is exactly the same bound storageclasses.go puts on the
// declaration feed (never touch a foreign driver's objects), so the
// walk can neither miss a KubuSAN class nor reach a foreign one.
//
// Why owned OUTSIDE the generic apply() loop — the ensureNodeSCC
// family (see the sccKind comment in Reconcile): a profile is
// admin-edited shared state.  CDI itself writes it (it owns the
// object; admins patch it per docs/1; newer CDI versions reshape
// entries), and apply()'s full-object Update toward an embedded spec
// would squash whatever an administrator added between two passes —
// the exact failure this feature must never produce, because the
// admin's profile is frequently the only reason a custom class works
// at all.  So every write is a merge patch carrying an optimistic-
// lock precondition (MergeFromWithOptimisticLock + RetryOnConflict),
// merging into the freshly read live object.
//
// The merge contract (issue #570's acceptance bar):
//   - profile missing         → create it with the canonical four,
//   - claimPropertySets empty → set the canonical four,
//   - entries present         → the profile starts with our canonical
//     four in pinned order — live entries are kept verbatim and only
//     MOVED (reordering our own four is explicitly desired: entry 0
//     is the DataVolume default and must be RWX/Block; the field's
//     today shape, the docs/1 or #570 workaround patch, has them in
//     another order) — followed by every non-canonical entry
//     (administrator additions, future CDI shapes) in its original
//     relative order, content untouched.
//
// Never removed, no other spec field touched — not vendor, not
// cloneStrategy, not volumeModeAccessModes.  A profile with no
// StorageClass behind it is left alone: CDI owns those objects'
// lifecycle, including cleanup (CDI deletes the profile of a class
// that no longer exists).  For the same reason a created profile
// carries NO ownerReferences and no kubusan.io/managed marker: this
// operator merges fields into someone else's object and must not look
// like it owns the object.  Uninstall therefore deliberately leaves
// the profiles behind — they are CDI's objects, CDI recreates one for
// every StorageClass it sees anyway, and an ownerReference (OLM would
// delete them with the CSV) or an uninstall sweep would just fight
// CDI over objects that are inert the moment their StorageClass is
// gone (documented in docs/5).
//
// The gate: without the cdi.kubevirt.io API there is nothing to merge
// into and the step skips silently — no error, no event, no log
// spam; a plain Kubernetes cluster must not pay for a feature it has
// no use for.  Per-profile failures never abort the walk (one
// unreachable profile must not hold the others back, issue #326's
// rule); the joined errors make the pass retry in 10 s.
func (r *Reconciler) ensureCdiStorageProfiles(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("operand-reconciler")

	present, err := resourcePresent(r.APIPresence, cdiAPIGroupVersion, cdiStorageProfileResource)
	if err != nil {
		return fmt.Errorf("checking %s availability: %w", cdiAPIGroupVersion, err)
	}
	if !present {
		logger.V(1).Info("no StorageProfiles API (OpenShift Virtualization not installed?); skipping CDI profile convergence")
		return nil
	}

	classes := &unstructured.UnstructuredList{}
	classes.SetGroupVersionKind(storageClassListGVK())
	if err := r.Client.List(ctx, classes); err != nil {
		return fmt.Errorf("listing storage classes: %w", err)
	}

	var errs []error
	for i := range classes.Items {
		if provisioner, _, _ := unstructured.NestedString(classes.Items[i].Object, "provisioner"); provisioner != config.Domain {
			continue
		}
		name := classes.Items[i].GetName()
		change, err := r.ensureCdiStorageProfile(ctx, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("StorageProfile %q: %w", name, err))
			continue
		}
		switch {
		case change.created:
			logger.Info("created the CDI StorageProfile with KubuSAN's claim property sets",
				"storageProfile", name, "sets", len(kubusanClaimPropertySets))
		case change.added > 0:
			logger.Info("merged the missing claim property sets into the CDI StorageProfile",
				"storageProfile", name, "added", change.added, "reordered", change.reordered)
		case change.reordered:
			logger.Info("re-pinned KubuSAN's claim property sets to the canonical order "+
				"(entry 0 is the DataVolume default and must be ReadWriteMany/Block, issue #570)",
				"storageProfile", name)
		}
	}
	return errors.Join(errs...)
}

// ensureCdiStorageProfile converges one profile.  The whole
// read-merge-patch rides RetryOnConflict with an optimistic-lock
// precondition on the patch: an administrator (or CDI) edit that
// lands between the Get and the Patch turns into a Conflict and a
// re-merge against the fresh read, never a silent overwrite — the
// same optimistic-concurrency idiom as the SCC users grant.
func (r *Reconciler) ensureCdiStorageProfile(ctx context.Context, name string) (profileChange, error) {
	var change profileChange
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		profile := newStorageProfile()
		getErr := r.Client.Get(ctx, client.ObjectKey{Name: name}, profile)
		if apierrors.IsNotFound(getErr) {
			fresh := newStorageProfile()
			fresh.SetName(name)
			if err := unstructured.SetNestedField(fresh.Object,
				claimPropertySetsValue(kubusanClaimPropertySets), "spec", "claimPropertySets"); err != nil {
				return err
			}
			// The profile is the profile OF its class; CDI's
			// auto-created ones carry the field, and a create that
			// left it out would name the class only through the
			// metadata name.
			if err := unstructured.SetNestedField(fresh.Object, name, "spec", "storageClassName"); err != nil {
				return err
			}
			if err := r.Client.Create(ctx, fresh); err != nil {
				if apierrors.IsAlreadyExists(err) {
					// CDI (or a human) created it between Get and
					// Create; Conflict retriggers the whole
					// read-merge against the live object.
					return err
				}
				return err
			}
			change = profileChange{created: true, added: len(kubusanClaimPropertySets)}
			return nil
		}
		if getErr != nil {
			return getErr
		}

		desired, added, reordered, err := desiredClaimPropertySets(profile)
		if err != nil {
			return fmt.Errorf("merging spec.claimPropertySets: %w", err)
		}
		if added == 0 && !reordered {
			return nil // every combination present in pinned order: no write
		}
		patch := client.MergeFromWithOptions(profile.DeepCopy(),
			client.MergeFromWithOptimisticLock{})
		if err := unstructured.SetNestedField(profile.Object, desired, "spec", "claimPropertySets"); err != nil {
			return err
		}
		if err := r.Client.Patch(ctx, profile, patch); err != nil {
			return err
		}
		change = profileChange{added: added, reordered: reordered}
		return nil
	})
	if err != nil {
		return profileChange{}, err
	}
	return change, nil
}

// desiredClaimPropertySets computes the value the live profile's
// spec.claimPropertySets must take: the canonical four first — each
// either the FIRST live entry declaring that combination (kept
// verbatim, including any extra per-entry fields an administrator
// added: this moves entries, it does not rewrite them) or a fresh
// canonical entry (counted in added) — followed by every remaining
// live entry in its original relative order.  Entries that do not
// parse as a (accessModes, volumeMode) pair are opaque but real
// content: kept in the tail and treated as covering nothing; the
// worst case is one redundant canonical entry, which CDI's
// first-match defaulting tolerates.
//
// reordered reports whether the canonical prefix moved live entries
// out of their stored order (or appended into a tail that was not
// empty).  The comparison is safe against the number-type drift that
// makes naive DeepEqual on live objects noisy: the unchanged case
// reuses the live values themselves, so element equality here is
// object identity, never structural equality of reparsed numbers.
func desiredClaimPropertySets(profile *unstructured.Unstructured) (desired []any, added int, reordered bool, err error) {
	live, found, err := unstructured.NestedSlice(profile.Object, "spec", "claimPropertySets")
	if err != nil {
		return nil, 0, false, err
	}
	if !found {
		live = []any{}
	}

	// Parse once; a parse failure of the two merged fields is an
	// error (loud beats guessing), an unparsable SHAPE is opaque
	// content (kept, covers nothing).
	keys := make([]string, len(live))
	parsed := make([]bool, len(live))
	for i, entry := range live {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		modes, _, err := unstructured.NestedStringSlice(m, "accessModes")
		if err != nil {
			return nil, 0, false, fmt.Errorf("entry %d: accessModes: %w", i, err)
		}
		mode, _, err := unstructured.NestedString(m, "volumeMode")
		if err != nil {
			return nil, 0, false, fmt.Errorf("entry %d: volumeMode: %w", i, err)
		}
		keys[i] = claimPropertySet{accessModes: modes, volumeMode: mode}.key()
		parsed[i] = true
	}

	consumed := make([]bool, len(live))
	desired = make([]any, 0, len(live)+len(kubusanClaimPropertySets))
	for _, want := range kubusanClaimPropertySets {
		idx := -1
		for i := range live {
			if !consumed[i] && parsed[i] && keys[i] == want.key() {
				idx = i
				break
			}
		}
		if idx < 0 {
			desired = append(desired, claimPropertySetValue(want))
			added++
			continue
		}
		consumed[idx] = true
		desired = append(desired, live[idx])
	}
	for i := range live {
		if !consumed[i] {
			desired = append(desired, live[i])
		}
	}
	// A reorder only exists at equal length: added entries already
	// change the array on their own account.
	reordered = len(live) == len(desired) && !sameValues(live, desired)
	return desired, added, reordered, nil
}

// sameValues compares two unstructured slices element-wise by
// identity-or-value equality.  Every element of `desired` IS the
// corresponding live element (or brand new), so a false here can only
// mean the order moved — the number-type drift equality.go worries
// about cannot arise (nothing is reparsed).
func sameValues(a, b []any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !reflect.DeepEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func claimPropertySetValue(s claimPropertySet) map[string]any {
	modes := make([]any, 0, len(s.accessModes))
	for _, m := range s.accessModes {
		modes = append(modes, m)
	}
	return map[string]any{
		"accessModes": modes,
		"volumeMode":  s.volumeMode,
	}
}

func claimPropertySetsValue(sets []claimPropertySet) []any {
	out := make([]any, 0, len(sets))
	for _, s := range sets {
		out = append(out, claimPropertySetValue(s))
	}
	return out
}
