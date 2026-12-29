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

package capacityreporting

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/inf.v0"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/Azure/ARO-HCP/arohcp-cosmos-client/api/fleetapi"
	"github.com/Azure/ARO-HCP/internal/kuberesources"
)

const (
	cpuReserveThresholdPercent      int64 = 10
	memoryReserveThresholdPercent   int64 = 10
	swiftNICReserveThresholdPercent int64 = 10

	capacityReportMaxAge = 5 * time.Minute
)

type pressureSettings struct {
	cpuReservePercent      int64
	memoryReservePercent   int64
	swiftNICReservePercent int64
}

func defaultPressureSettings() pressureSettings {
	return pressureSettings{cpuReserveThresholdPercent, memoryReserveThresholdPercent, swiftNICReserveThresholdPercent}
}

func unknownPressure(reason, message string) metav1.Condition {
	return metav1.Condition{Type: fleetapi.ConditionTypePressure, Status: metav1.ConditionUnknown, Reason: reason, Message: message}
}

// evaluatePressure uses only persisted scheduling evidence. Validate every
// resource before deciding True or False: invalid memory must not be hidden by
// an otherwise valid CPU pressure result.
func evaluatePressure(status fleetapi.ManagementClusterSchedulingStatus, now time.Time, settings pressureSettings) metav1.Condition {
	for _, check := range []struct{ condition, reason string }{
		{fleetapi.ConditionTypeCapacityDataCurrent, "CapacityCollectionNotCurrent"},
		{fleetapi.ConditionTypeScalingDataCurrent, "ScalingCollectionNotCurrent"},
	} {
		condition := meta.FindStatusCondition(status.Conditions, check.condition)
		if condition == nil {
			return unknownPressure(check.reason, check.condition+" is missing; check the reporting controller")
		}
		if condition.Status != metav1.ConditionTrue {
			return unknownPressure(check.reason, fmt.Sprintf("%s=%s: %s: %s", condition.Type, condition.Status, condition.Reason, condition.Message))
		}
	}
	reportedAt := status.ObservedResources.LastReportedAt
	if reportedAt.IsZero() {
		return unknownPressure("MissingCapacityReportTimestamp", "ObservedResources.LastReportedAt is missing; await a successful collection")
	}
	if reportedAt.After(now) {
		return unknownPressure("InvalidCapacityReportTimestamp", "ObservedResources.LastReportedAt is in the future; check collector clocks")
	}
	if now.Sub(reportedAt.Time) > capacityReportMaxAge {
		return unknownPressure("StaleCapacityReport", fmt.Sprintf("ObservedResources.LastReportedAt=%s exceeds maximum age %s; check the reporting pipeline", reportedAt.UTC().Format(time.RFC3339), capacityReportMaxAge))
	}

	// A healthy ceiling can keep its publication timestamp indefinitely.
	publishedAt := status.ScaleCeiling.LastReportedAt
	if publishedAt.IsZero() {
		return unknownPressure("MissingScaleCeilingTimestamp", "ScaleCeiling.LastReportedAt is missing; await a successful collection")
	}
	if publishedAt.After(now) {
		return unknownPressure("InvalidScaleCeilingTimestamp", "ScaleCeiling.LastReportedAt is in the future; check collector clocks")
	}

	var low []string
	for _, check := range []struct {
		name      corev1.ResourceName
		threshold int64
	}{
		{corev1.ResourceCPU, settings.cpuReservePercent},
		{corev1.ResourceMemory, settings.memoryReservePercent},
		{kuberesources.SwiftNICResourceName, settings.swiftNICReservePercent},
	} {
		capacity, hasCapacity := status.ScaleCeiling.Capacity[check.name]
		usage, hasUsage := status.ObservedResources.Usage[check.name]
		requests, hasRequests := status.ObservedResources.Requests[check.name]
		if !hasCapacity || !hasUsage || !hasRequests {
			return unknownPressure("MissingResourceData", fmt.Sprintf("%s requires ScaleCeiling.Capacity, ObservedResources.Usage and ObservedResources.Requests entries", check.name))
		}
		if capacity.Sign() <= 0 || usage.Sign() < 0 || requests.Sign() < 0 {
			return unknownPressure("InvalidResourceData", fmt.Sprintf("%s requires positive scale-ceiling capacity and nonnegative usage/requests", check.name))
		}
		if check.threshold < 0 || check.threshold > 100 {
			return unknownPressure("InvalidReserveThreshold", fmt.Sprintf("%s reserve threshold must be between 0 and 100", check.name))
		}
		occupancy := usage
		if requests.Cmp(usage) > 0 {
			occupancy = requests
		}
		remaining := capacity.DeepCopy()
		remaining.Sub(occupancy)
		// Compare exactly, including equality and fractional CPU quantities.
		reserve := new(inf.Dec).Mul(remaining.AsDec(), inf.NewDec(100, 0))
		minimum := new(inf.Dec).Mul(capacity.AsDec(), inf.NewDec(check.threshold, 0))
		if reserve.Cmp(minimum) < 0 {
			low = append(low, string(check.name)+" reserve is below threshold")
		}
	}
	if len(low) > 0 {
		return metav1.Condition{Type: fleetapi.ConditionTypePressure, Status: metav1.ConditionTrue, Reason: "InsufficientReserve", Message: strings.Join(low, "; ")}
	}
	return metav1.Condition{Type: fleetapi.ConditionTypePressure, Status: metav1.ConditionFalse, Reason: "AdequateReserve", Message: "CPU, memory and Swift NIC reserves meet their respective thresholds"}
}
