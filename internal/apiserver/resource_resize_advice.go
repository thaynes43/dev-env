package apiserver

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
)

func (s *Server) resourceResizeAdvice(ctx context.Context, sess *v1alpha1.AgentSession, sizing *apiv1.ResourceSizing, claim *corev1.PersistentVolumeClaim) *apiv1.ResourceResizeAdvice {
	a := sizing.Actual
	if a == nil {
		return nil
	}
	memory := a.Memory != nil && a.Memory.NearLimit
	home := a.Home != nil && a.Home.Bytes != nil && a.Home.Bytes.Pressure != ""
	inodes := a.Home != nil && a.Home.Inodes != nil && a.Home.Inodes.Pressure != ""
	if !memory && !home && !inodes {
		return nil
	}
	advice := &apiv1.ResourceResizeAdvice{}
	refusal := controller.SessionResizeStateRefusal(sess)
	if refusal == "" {
		refusal = s.namedCoordinatorResizeRefusal(sess)
	}
	if refusal != "" {
		if memory {
			advice.Memory = &apiv1.ResourceGrowthAdvice{Reason: refusal}
		}
		if home || inodes {
			advice.HomeBytes = &apiv1.ResourceGrowthAdvice{Reason: refusal}
		}
		return advice
	}
	if !memory && !home {
		return nil
	}
	task := sess.Spec.Mode == v1alpha1.ModeTask
	tmpl, err := s.readResizeTemplates(ctx)
	var ceilings v1alpha1.ResourceQuantities
	if err == nil {
		ceilings, err = v1alpha1.ParseSessionResources(tmpl.ResourceCeilings, true)
	}
	blocked := ""
	switch {
	case err != nil:
		blocked = "The enabled resource ceilings are Unknown."
	case !task && sess.HomeResizePending():
		blocked = "Wait for the current HOME resize request to finish."
	}
	if memory {
		advice.Memory = memoryResizeAdvice(sizing, task || claim != nil, ceilings.Memory, blocked)
	}
	if home && task {
		advice.HomeBytes = &apiv1.ResourceGrowthAdvice{Reason: "The HOME size is fixed for this task run."}
	} else if home {
		advice.HomeBytes = homeResizeAdvice(claim, ceilings.Home, blocked)
	}
	return advice
}

func memoryResizeAdvice(sizing *apiv1.ResourceSizing, claimKnown bool, ceiling resource.Quantity, blocked string) *apiv1.ResourceGrowthAdvice {
	switch {
	case blocked != "":
		return &apiv1.ResourceGrowthAdvice{Reason: blocked}
	case ceiling.IsZero():
		return &apiv1.ResourceGrowthAdvice{Reason: "Memory growth is disabled."}
	case !claimKnown:
		return &apiv1.ResourceGrowthAdvice{Reason: "The owned HOME claim is Unknown."}
	case sizing.Requested == nil || sizing.Requested.MemoryLimit == "":
		return &apiv1.ResourceGrowthAdvice{Reason: "The requested memory limit is Unknown."}
	}
	base := *resource.NewQuantity(sizing.Actual.Memory.LimitBytes, resource.BinarySI)
	for _, value := range []string{sizing.Requested.MemoryLimit, enactedMemoryLimit(sizing.Actual.Compute)} {
		if size, err := resource.ParseQuantity(value); err == nil && size.Cmp(base) > 0 {
			base = size
		}
	}
	return boundedResizeAdvice(base, ceiling, "Memory")
}

func enactedMemoryLimit(compute *apiv1.ComputeResources) string {
	if compute == nil {
		return ""
	}
	return compute.MemoryLimit
}

func homeResizeAdvice(claim *corev1.PersistentVolumeClaim, ceiling resource.Quantity, blocked string) *apiv1.ResourceGrowthAdvice {
	switch {
	case blocked != "":
		return &apiv1.ResourceGrowthAdvice{Reason: blocked}
	case ceiling.IsZero():
		return &apiv1.ResourceGrowthAdvice{Reason: "HOME growth is disabled."}
	case claim == nil || claim.Spec.StorageClassName == nil || *claim.Spec.StorageClassName == "" || claim.Spec.Resources.Requests.Storage().Sign() <= 0:
		return &apiv1.ResourceGrowthAdvice{Reason: "The HOME claim has no verified storage request and class for expansion."}
	}
	return boundedResizeAdvice(*claim.Spec.Resources.Requests.Storage(), ceiling, "HOME")
}

func boundedResizeAdvice(base, ceiling resource.Quantity, name string) *apiv1.ResourceGrowthAdvice {
	if base.Cmp(ceiling) >= 0 {
		return &apiv1.ResourceGrowthAdvice{Reason: name + " is at or above its enabled ceiling."}
	}
	// Comparing against half first avoids overflowing a valid large HOME size.
	target := ceiling.Value()
	if base.Value() <= target/2 {
		target = base.Value() * 2
	}
	return &apiv1.ResourceGrowthAdvice{Target: resource.NewQuantity(target, resource.BinarySI).String()}
}
