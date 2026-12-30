/*
Copyright 2020 The Ceph-CSI Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package persistentvolume

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cephfsstore "github.com/ceph/ceph-csi/internal/cephfs/store"
	ctrl "github.com/ceph/ceph-csi/internal/controller"
	"github.com/ceph/ceph-csi/internal/rbd"
	"github.com/ceph/ceph-csi/internal/util"
	"github.com/ceph/ceph-csi/internal/util/log"
)

// ReconcilePersistentVolume reconciles a PersistentVolume object.
type ReconcilePersistentVolume struct {
	client client.Client
	config ctrl.Config
	Locks  *util.IDLocker
}

var (
	_ reconcile.Reconciler = &ReconcilePersistentVolume{}
	_ ctrl.Manager         = &ReconcilePersistentVolume{}
)

// Init will add the ReconcilePersistentVolume to the list.
func Init() {
	// add ReconcilePersistentVolume to the list
	ctrl.ControllerList = append(ctrl.ControllerList, &ReconcilePersistentVolume{})
}

// Add adds the newPVReconciler.
func (r *ReconcilePersistentVolume) Add(mgr manager.Manager, config ctrl.Config) error {
	return add(mgr, newPVReconciler(mgr, config), config)
}

// Reconcile reconciles the PersistentVolume object and creates a new omap entries
// for the volume.
func (r *ReconcilePersistentVolume) Reconcile(ctx context.Context,
	request reconcile.Request,
) (reconcile.Result, error) {
	pv := &corev1.PersistentVolume{}
	err := r.client.Get(ctx, request.NamespacedName, pv)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}

		return reconcile.Result{}, err
	}
	// Check if the object is under deletion
	if !pv.GetDeletionTimestamp().IsZero() {
		return reconcile.Result{}, nil
	}

	err = r.reconcilePV(ctx, pv)
	if err != nil {
		return reconcile.Result{}, err
	}

	return reconcile.Result{}, nil
}

// reconcilePV will extract the image details from the pv spec and regenerates
// the omap data.
func (r *ReconcilePersistentVolume) reconcilePV(ctx context.Context, obj runtime.Object) error {
	pv, ok := obj.(*corev1.PersistentVolume)
	if !ok {
		return nil
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != r.config.DriverName {
		return nil
	}
	// PV is not attached to any PVC
	if pv.Spec.ClaimRef == nil {
		return nil
	}

	pvcNamespace := pv.Spec.ClaimRef.Namespace
	requestName := pv.Name
	volumeHandler := pv.Spec.CSI.VolumeHandle
	if checkStaticVolume(pv) {
		return nil
	}

	// Take lock to process only one volumeHandle at a time.
	if ok := r.Locks.TryAcquire(pv.Spec.CSI.VolumeHandle); !ok {
		return fmt.Errorf(util.VolumeOperationAlreadyExistsFmt, pv.Spec.CSI.VolumeHandle)
	}
	defer r.Locks.Release(pv.Spec.CSI.VolumeHandle)

	ref, err := journalSecretRef(pv.Spec.CSI)
	if err != nil {
		return err
	}
	cr, err := r.getCredentials(ctx, ref.Name, ref.Namespace)
	if err != nil {
		log.ErrorLogMsg("failed to get credentials from secret %s", err)

		return err
	}
	defer cr.DeleteCredentials()

	// Determine PV type from volume attributes and dispatch accordingly.
	// CephFS PVs always have "fsName" in their volume attributes (required
	// StorageClass parameter), while RBD PVs do not.
	_, isCephFS := pv.Spec.CSI.VolumeAttributes["fsName"]
	if isCephFS {
		err = cephfsstore.SetSubVolCSIMetadata(
			ctx,
			pv.Spec.CSI.VolumeAttributes,
			volumeHandler,
			requestName,
			pv.Spec.ClaimRef.Name,
			pvcNamespace,
			r.config.ClusterName,
			r.config.InstanceID,
			cr)
		if err != nil {
			log.ErrorLogMsg("failed to set CephFS subvolume metadata %s", err)

			return err
		}

		return nil
	}

	// The cgroup v2 QoS metadata is intentionally not propagated during
	// clone/snapshot/mirroring, so it is lost once the omap is regenerated.
	// Restore it from the PV's VolumeAttributesClass, reusing the connected
	// volume returned by RegenerateJournal.
	vacParams, err := r.getVolumeAttributesClassParameters(ctx, pv)
	if err != nil {
		log.ErrorLogMsg("failed to get VolumeAttributesClass parameters %v", err)

		return err
	}

	rbdVol, err := rbd.RegenerateJournal(
		pv.Spec.CSI.VolumeAttributes,
		pv.Spec.ClaimRef.Name,
		volumeHandler,
		requestName,
		pvcNamespace,
		r.config.ClusterName,
		r.config.InstanceID,
		cr)
	if err != nil {
		log.ErrorLogMsg("failed to regenerate journal %s", err)

		return err
	}
	defer rbdVol.Destroy(ctx)

	if rbdVol.VolID != volumeHandler {
		log.DebugLog(ctx, "volumeHandler changed from %s to %s", volumeHandler, rbdVol.VolID)
	}

	err = rbdVol.RegenerateCgroupQoS(ctx, vacParams)
	if err != nil {
		log.ErrorLogMsg("failed to regenerate cgroup QoS %s", err)

		return err
	}

	// Only the intermediate parent image and its snapshot are changed, never
	// the volume, and the parent is repaired in place even when it is in the
	// trash. The repair therefore runs for every dynamically provisioned RBD
	// volume; volumes without a parent are a no-op.
	err = rbdVol.EnsureFastDiffFeatures(ctx)
	if err != nil {
		log.ErrorLogMsg("failed to repair fast-diff features of parent image for PV %s: %v", pv.Name, err)

		return err
	}
	log.DebugLog(ctx, "fast-diff features of parent image reconciled for PV %s", pv.Name)

	return nil
}

// getVolumeAttributesClassParameters returns the parameters of the
// VolumeAttributesClass referenced by the PV, or nil when the PV does not
// reference one.
func (r *ReconcilePersistentVolume) getVolumeAttributesClassParameters(
	ctx context.Context,
	pv *corev1.PersistentVolume,
) (map[string]string, error) {
	if pv.Spec.VolumeAttributesClassName == nil || *pv.Spec.VolumeAttributesClassName == "" {
		return nil, nil
	}

	vacName := *pv.Spec.VolumeAttributesClassName
	vac := &storagev1.VolumeAttributesClass{}
	err := r.client.Get(ctx, types.NamespacedName{Name: vacName}, vac)
	if err != nil {
		return nil, fmt.Errorf("failed to get VolumeAttributesClass %s: %w", vacName, err)
	}

	if pv.Spec.CSI.Driver != vac.DriverName {
		return nil, errors.New("driver name in VAC and PV are not matching")
	}

	return vac.Parameters, nil
}

// newReconciler returns a ReconcilePersistentVolume.
func newPVReconciler(mgr manager.Manager, config ctrl.Config) reconcile.Reconciler {
	r := &ReconcilePersistentVolume{
		client: mgr.GetClient(),
		config: config,
		Locks:  util.NewIDLocker(),
	}

	return r
}

// shouldReconcileBasedOnDriver determines if reconciliation should proceed based on the driver name.
//
// It returns false in the following cases:
// - The object is nil.
// - The object has a deletion timestamp.
//
// If the "pv.kubernetes.io/provisioned-by" annotation is missing, returns true.
// If the annotation exists, returns true only if the value matches the provided driverName.
func shouldReconcileBasedOnDriver(obj client.Object, driverName string) bool {
	if obj == nil {
		return false
	}

	if !obj.GetDeletionTimestamp().IsZero() {
		// skip if the PV is under deletion
		return false
	}

	annotations := obj.GetAnnotations()
	val, ok := annotations["pv.kubernetes.io/provisioned-by"]

	if !ok {
		// return true as this annotation might have been removed.
		return true
	}

	return val == driverName
}

func add(mgr manager.Manager, r reconcile.Reconciler, config ctrl.Config) error {
	eventFilterPredicate := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return shouldReconcileBasedOnDriver(e.Object, config.DriverName)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return shouldReconcileBasedOnDriver(e.ObjectNew, config.DriverName)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			// Ignore delete events
			return false
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return shouldReconcileBasedOnDriver(e.Object, config.DriverName)
		},
	}
	// Create a new controller builder
	build := builder.ControllerManagedBy(mgr).Named(
		"persistentvolume-controller").WithOptions(
		controller.Options{MaxConcurrentReconciles: 1})

	// Watch for changes to PersistentVolumes metadata.
	// This will only cache the PV metadata not the complete spec and status in cache
	err := build.WatchesMetadata(&corev1.PersistentVolume{}, &handler.EnqueueRequestForObject{}).
		WithEventFilter(eventFilterPredicate).Complete(r)

	return err
}

// journalSecretRef returns the credentials used to regenerate a PV's OMAP.
// Topology classes omit the sidecar Secret references on the PV.
func journalSecretRef(source *corev1.CSIPersistentVolumeSource) (*corev1.SecretReference, error) {
	if source.ControllerExpandSecretRef != nil {
		return source.ControllerExpandSecretRef, nil
	}
	if source.NodeStageSecretRef != nil {
		return source.NodeStageSecretRef, nil
	}

	group := source.VolumeAttributes[util.TopologyGroupKey]
	if _, isCephFS := source.VolumeAttributes["fsName"]; isCephFS || group == "" {
		return nil, errors.New("secret name or secret namespace is empty")
	}

	var vi util.CSIIdentifier
	if err := vi.DecomposeCSIID(source.VolumeHandle); err != nil {
		return nil, fmt.Errorf("failed to decode volume handle: %w", err)
	}
	if source.VolumeAttributes[util.ClusterIDKey] != vi.ClusterID {
		return nil, errors.New("volume context clusterID does not match volume ID")
	}

	return util.GetTopologySecretRef(vi.ClusterID, false)
}

func (r *ReconcilePersistentVolume) getCredentials(
	ctx context.Context,
	name,
	namespace string,
) (*util.Credentials, error) {
	var cr *util.Credentials

	if name == "" || namespace == "" {
		errStr := "secret name or secret namespace is empty"
		log.ErrorLogMsg("%v", errStr)

		return nil, errors.New(errStr)
	}
	secret := &corev1.Secret{}
	err := r.client.Get(ctx,
		types.NamespacedName{Name: name, Namespace: namespace},
		secret)
	if err != nil {
		return nil, fmt.Errorf("error getting secret %s in namespace %s: %w", name, namespace, err)
	}

	credentials := map[string]string{}
	for key, value := range secret.Data {
		credentials[key] = string(value)
	}

	cr, err = util.NewUserCredentials(credentials)
	if err != nil {
		log.ErrorLogMsg("failed to get user credentials %s", err)

		return nil, err
	}

	return cr, nil
}

func checkStaticVolume(pv *corev1.PersistentVolume) bool {
	return pv.Spec.CSI.VolumeAttributes["staticVolume"] == "true"
}
