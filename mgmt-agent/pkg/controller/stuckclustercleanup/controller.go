// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package stuckclustercleanup

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	cleanup "github.com/Azure/ARO-HCP/internal/stuckclustercleanup"
	"github.com/Azure/ARO-HCP/internal/utils"
)

const (
	ControllerName   = "StuckInDeletionHostedClusterCleanup"
	recheckInterval  = 15 * time.Second
	inactiveInterval = 5 * time.Minute
	requestRetention = 14 * 24 * time.Hour
)

type requestKey string

func (k requestKey) AddLoggerValues(logger logr.Logger) logr.Logger {
	return logger.WithValues("cleanupRequest", string(k))
}

type Controller struct {
	name     string
	client   dynamic.Interface
	informer cache.SharedIndexInformer
	queue    workqueue.TypedRateLimitingInterface[requestKey]
}

func NewController(client dynamic.Interface) (*Controller, error) {
	informer := dynamicinformer.NewDynamicSharedInformerFactory(client, 0).ForResource(cleanup.Resource).Informer()
	c := &Controller{
		name: ControllerName, client: client, informer: informer,
		queue: workqueue.NewTypedRateLimitingQueueWithConfig(
			workqueue.DefaultTypedControllerRateLimiter[requestKey](),
			workqueue.TypedRateLimitingQueueConfig[requestKey]{Name: ControllerName}),
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: c.enqueue,
		UpdateFunc: func(old, current any) {
			before := old.(*unstructured.Unstructured)
			after := current.(*unstructured.Unstructured)
			if before.GetGeneration() != after.GetGeneration() ||
				before.GetAnnotations()[cleanup.AuthorizationAnnotation] != after.GetAnnotations()[cleanup.AuthorizationAnnotation] {
				c.enqueue(current)
			}
		},
	}); err != nil {
		c.queue.ShutDown()
		return nil, utils.TrackError(err)
	}
	return c, nil
}

func (c *Controller) enqueue(obj any) {
	c.queue.Add(requestKey(obj.(*unstructured.Unstructured).GetName()))
}

func (c *Controller) Run(ctx context.Context) error {
	defer c.queue.ShutDown()
	ctx = utils.ContextWithControllerName(ctx, c.name)
	ctx = utils.ContextWithLogger(ctx, utils.LoggerFromContext(ctx).WithValues(utils.LogValues{}.AddControllerName(c.name)...))
	stop := context.AfterFunc(ctx, c.queue.ShutDown)
	defer stop()
	go func() {
		defer utilruntime.HandleCrash()
		c.informer.RunWithContext(ctx)
	}()
	if !cache.WaitForCacheSync(ctx.Done(), c.informer.HasSynced) {
		if ctx.Err() != nil {
			return nil
		}
		return utils.TrackError(fmt.Errorf("cleanup request informer failed to sync"))
	}
	for c.processNext(ctx) {
	}
	return nil
}

func (c *Controller) processNext(ctx context.Context) bool {
	key, shutdown := c.queue.Get()
	if shutdown {
		return false
	}
	defer c.queue.Done(key)
	logger := utils.AddLoggerValues(utils.LoggerFromContext(ctx), key)
	ctx = utils.ContextWithLogger(ctx, logger)
	delay, err := c.sync(ctx, string(key))
	if err != nil {
		logger.Error(err, "Cleanup reconciliation failed")
		c.queue.AddRateLimited(key)
		return true
	}
	c.queue.Forget(key)
	if delay > 0 {
		c.queue.AddAfter(key, delay)
	}
	return true
}

type progress struct {
	reason  string
	message string
	done    bool
}

func (c *Controller) sync(ctx context.Context, name string) (time.Duration, error) {
	requests := c.client.Resource(cleanup.Resource)
	obj, err := requests.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return 0, nil
	}
	if err != nil {
		return 0, utils.TrackError(err)
	}
	if obj.GetDeletionTimestamp() != nil {
		return 0, nil
	}
	var request cleanup.Request
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &request); err != nil {
		return 0, utils.TrackError(err)
	}
	logger := utils.LoggerFromContext(ctx).WithValues(
		"hostedCluster", request.Spec.HostedClusterName,
		"hostedClusterNamespace", request.Spec.HostedClusterNamespace,
		"controlPlaneNamespace", request.Spec.ControlPlaneNamespace,
	)
	ctx = utils.ContextWithLogger(ctx, logger)
	authorization := request.Annotations[cleanup.AuthorizationAnnotation]
	if authorization == cleanup.PausedAuthorization {
		return 0, nil
	}
	expiresAt, parseErr := time.Parse(time.RFC3339, authorization)
	reapAt := request.CreationTimestamp.Add(requestRetention)
	if parseErr == nil {
		reapAt = expiresAt.Add(requestRetention)
	}
	if time.Now().After(reapAt) {
		uid, version := obj.GetUID(), obj.GetResourceVersion()
		err := requests.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}})
		if apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, utils.TrackError(err)
	}

	if request.Status != nil && meta.IsStatusConditionTrue(request.Status.Conditions, cleanup.ConditionSuccessfullyDeleted) {
		return time.Until(reapAt), nil
	}
	result, actionErr := c.cleanup(ctx, request.Spec, expiresAt)
	if actionErr != nil {
		result = progress{reason: "CleanupError", message: utils.ErrorMessageWithoutLineTracking(actionErr)}
	}
	statusErr := c.updateStatus(ctx, requests, obj, &request, result)
	if actionErr != nil || statusErr != nil {
		return 0, utils.TrackError(errors.Join(actionErr, statusErr))
	}
	if result.done {
		return time.Until(reapAt), nil
	}
	if !time.Now().Before(expiresAt) || result.reason == "AwaitingAuthorization" {
		return min(inactiveInterval, time.Until(reapAt)), nil
	}
	return recheckInterval, nil
}

func (c *Controller) updateStatus(ctx context.Context, requests dynamic.ResourceInterface, obj *unstructured.Unstructured, request *cleanup.Request, result progress) error {
	if request.Status == nil {
		request.Status = &cleanup.Status{}
	}
	condition := metav1.Condition{
		Type: cleanup.ConditionSuccessfullyDeleted, Status: metav1.ConditionFalse,
		ObservedGeneration: obj.GetGeneration(), Reason: result.reason, Message: result.message,
	}
	if result.done {
		condition.Status = metav1.ConditionTrue
	}
	if !meta.SetStatusCondition(&request.Status.Conditions, condition) {
		return nil
	}
	status, err := runtime.DefaultUnstructuredConverter.ToUnstructured(request.Status)
	if err != nil {
		return utils.TrackError(err)
	}
	obj.Object["status"] = status
	if _, err := requests.UpdateStatus(ctx, obj, metav1.UpdateOptions{}); err != nil {
		return utils.TrackError(err)
	}
	utils.LoggerFromContext(ctx).Info("Cleanup status changed", "reason", result.reason, "message", result.message, "successfullyDeleted", result.done)
	return nil
}
