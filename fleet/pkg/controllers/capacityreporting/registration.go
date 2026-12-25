// Copyright 2026 Microsoft Corporation
// Licensed under the Apache License 2.0.

package capacityreporting

import (
	"strings"
	"time"

	"github.com/Azure/ARO-HCP/fleet/pkg/controllers/base"
	"github.com/Azure/ARO-HCP/fleet/pkg/controllers/controllerconfig"
)

func Register(registry map[string]controllerconfig.ControllerRegistration) {
	registry[strings.ToLower(EnsureCapacityReadDesireControllerName)] = controllerconfig.ControllerRegistration{
		Workers: 1,
		Instantiate: func(ctx controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
			stampInformer, _ := ctx.FleetInformers.Stamps()
			managementClusterInformer, _ := ctx.FleetInformers.ManagementClusters()
			return NewEnsureCapacityReadDesireController(
				managementClusterInformer, stampInformer, ctx.KubeApplierDBClients,
				base.StampWatchingControllerConfig{CooldownPeriod: 5 * time.Minute},
			), nil
		},
	}
	registry[strings.ToLower(CapacityReportingControllerName)] = controllerconfig.ControllerRegistration{
		Workers: 1,
		Instantiate: func(ctx controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
			stampInformer, _ := ctx.FleetInformers.Stamps()
			managementClusterInformer, _ := ctx.FleetInformers.ManagementClusters()
			readDesireInformer, readDesireLister := ctx.UnionKubeApplierInformers.ReadDesires()
			return NewCapacityReportingController(
				readDesireInformer, managementClusterInformer, stampInformer, ctx.FleetDBClient, readDesireLister,
				base.StampWatchingControllerConfig{CooldownPeriod: 5 * time.Minute},
			), nil
		},
	}
	registry[strings.ToLower(ManagementClusterScaleCeilingReportingControllerName)] = controllerconfig.ControllerRegistration{
		Workers: 1,
		Instantiate: func(ctx controllerconfig.ControllerContext) (controllerconfig.Runnable, error) {
			stampInformer, _ := ctx.FleetInformers.Stamps()
			managementClusterInformer, _ := ctx.FleetInformers.ManagementClusters()
			_, schedulingLister := ctx.FleetInformers.ManagementClusterSchedulings()
			_, readDesireLister := ctx.UnionKubeApplierInformers.ReadDesires()
			return NewManagementClusterScaleCeilingReportingController(
				managementClusterInformer, stampInformer, ctx.FleetDBClient, readDesireLister, ctx.Region,
				ctx.AzureCredential, ctx.AzureClientOptions,
				base.StampWatchingControllerConfig{Cooldown: newScaleCeilingCooldown(schedulingLister)},
			), nil
		},
	}
}
