/*
Copyright 2026 CodeReady Toolchain.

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

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"

	climcpv1alpha1 "github.com/codeready-toolchain/cli-mcp-operator/api/v1alpha1"
	"github.com/codeready-toolchain/cli-mcp-operator/pkg/session"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func (r *CliMcpInstanceReconciler) applyChildren(ctx context.Context, inst *climcpv1alpha1.CliMcpInstance, hmac *corev1.Secret) error {
	if err := r.applySandboxSA(ctx, inst); err != nil {
		return err
	}
	if err := r.applyMCPSA(ctx, inst); err != nil {
		return err
	}
	if err := r.applyMCPRole(ctx, inst); err != nil {
		return err
	}
	if err := r.applyMCPRoleBinding(ctx, inst); err != nil {
		return err
	}
	if err := r.applyService(ctx, inst); err != nil {
		return err
	}
	if err := r.applySandboxIngressNP(ctx, inst); err != nil {
		return err
	}
	if err := r.applyClientSA(ctx, inst); err != nil {
		return err
	}
	if err := r.applyClientRole(ctx, inst); err != nil {
		return err
	}
	if err := r.applyClientRoleBinding(ctx, inst); err != nil {
		return err
	}
	krp, err := r.applyKRPConfigMap(ctx, inst)
	if err != nil {
		return err
	}
	if err := r.applyProxy(ctx, inst); err != nil {
		return err
	}
	return r.applyDeployment(ctx, inst, hmac, krp)
}

func (r *CliMcpInstanceReconciler) applySandboxSA(ctx context.Context, inst *climcpv1alpha1.CliMcpInstance) error {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name:      sandboxSAName(inst.Name),
		Namespace: inst.Namespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sa, func() error {
		sa.Labels = instanceLabels(inst.Name)
		automount := false
		sa.AutomountServiceAccountToken = &automount
		return controllerutil.SetControllerReference(inst, sa, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("apply sandbox SA: %w", err)
	}
	return nil
}

func (r *CliMcpInstanceReconciler) applyMCPSA(ctx context.Context, inst *climcpv1alpha1.CliMcpInstance) error {
	sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name:      childName(inst.Name),
		Namespace: inst.Namespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, sa, func() error {
		sa.Labels = instanceLabels(inst.Name)
		return controllerutil.SetControllerReference(inst, sa, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("apply MCP SA: %w", err)
	}
	return nil
}

func mcpRoleRules(instance string) []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{
			APIGroups: []string{""},
			Resources: []string{"pods"},
			Verbs:     []string{"create", "get", "list", "watch", "update", "patch", "delete"},
		},
		{
			APIGroups: []string{""},
			Resources: []string{"secrets"},
			Verbs:     []string{"create", "delete"},
		},
		{
			APIGroups: []string{"discovery.k8s.io"},
			Resources: []string{"endpointslices"},
			Verbs:     []string{"list"},
		},
		{
			APIGroups:     []string{"networking.k8s.io"},
			Resources:     []string{"networkpolicies"},
			ResourceNames: []string{sandboxSAName(instance)},
			Verbs:         []string{"get"},
		},
	}
}

func (r *CliMcpInstanceReconciler) applyMCPRole(ctx context.Context, inst *climcpv1alpha1.CliMcpInstance) error {
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
		Name:      childName(inst.Name),
		Namespace: inst.Namespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, role, func() error {
		role.Labels = instanceLabels(inst.Name)
		role.Rules = mcpRoleRules(inst.Name)
		return controllerutil.SetControllerReference(inst, role, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("apply MCP Role: %w", err)
	}
	return nil
}

func (r *CliMcpInstanceReconciler) applyMCPRoleBinding(ctx context.Context, inst *climcpv1alpha1.CliMcpInstance) error {
	rb := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name:      childName(inst.Name),
		Namespace: inst.Namespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, rb, func() error {
		rb.Labels = instanceLabels(inst.Name)
		rb.RoleRef = rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     childName(inst.Name),
		}
		rb.Subjects = []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      childName(inst.Name),
			Namespace: inst.Namespace,
		}}
		return controllerutil.SetControllerReference(inst, rb, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("apply MCP RoleBinding: %w", err)
	}
	return nil
}

func (r *CliMcpInstanceReconciler) applyService(ctx context.Context, inst *climcpv1alpha1.CliMcpInstance) error {
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name:      childName(inst.Name),
		Namespace: inst.Namespace,
	}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		// component=server keeps Prometheus off the credential-proxy Service, which shares the instance label.
		svc.Labels = serverLabels(inst.Name)
		if svc.Annotations == nil {
			svc.Annotations = map[string]string{}
		}
		if r.OnOpenShift {
			svc.Annotations[openshiftServingCertAnnotation] = tlsSecretName(inst.Name)
		} else {
			delete(svc.Annotations, openshiftServingCertAnnotation)
		}
		clusterIP := svc.Spec.ClusterIP
		svc.Spec.Selector = serverLabels(inst.Name)
		svc.Spec.Ports = []corev1.ServicePort{{
			Name:       "https",
			Port:       proxyPort,
			TargetPort: intstr.FromString("https"),
			Protocol:   corev1.ProtocolTCP,
		}}
		if clusterIP != "" {
			svc.Spec.ClusterIP = clusterIP
		}
		return controllerutil.SetControllerReference(inst, svc, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("apply Service: %w", err)
	}
	return nil
}

func (r *CliMcpInstanceReconciler) applySandboxIngressNP(ctx context.Context, inst *climcpv1alpha1.CliMcpInstance) error {
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name:      sandboxSAName(inst.Name),
		Namespace: inst.Namespace,
	}}
	port := intstr.FromInt32(sandboxAgentPort)
	protocol := corev1.ProtocolTCP
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Labels = instanceLabels(inst.Name)
		np.Spec = networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: sandboxLabels(inst.Name)},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{{
					PodSelector: &metav1.LabelSelector{MatchLabels: serverLabels(inst.Name)},
				}},
				Ports: []networkingv1.NetworkPolicyPort{{
					Protocol: &protocol,
					Port:     &port,
				}},
			}},
			Egress: sandboxEgress(inst.Name),
		}
		return controllerutil.SetControllerReference(inst, np, r.Scheme)
	})
	if err != nil {
		return fmt.Errorf("apply sandbox ingress NetworkPolicy: %w", err)
	}
	return nil
}

func (r *CliMcpInstanceReconciler) applyDeployment(ctx context.Context, inst *climcpv1alpha1.CliMcpInstance, hmac *corev1.Secret, krp *corev1.ConfigMap) error {
	if r.Images.Server == "" {
		return fmt.Errorf("%s is empty", envRelatedImageServer)
	}
	if r.Images.KubeRBACProxy == "" {
		return fmt.Errorf("%s is empty", envRelatedImageKubeRBACProxy)
	}
	overlay := sandboxOverlay(inst.Spec.Sandbox, r.resolvedSandboxImage(inst.Spec.Sandbox))
	if overlay.Image == "" {
		return fmt.Errorf("sandbox image is empty: set spec.sandbox.image or %s", envRelatedImageSandbox)
	}
	ip, err := r.proxyClusterIP(ctx, inst)
	if err != nil {
		return err
	}
	overlay.ProxyClusterIP = ip
	args, err := mcpServerArgs(inst, overlay)
	if err != nil {
		return err
	}

	desired := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      childName(inst.Name),
		Namespace: inst.Namespace,
		Labels:    instanceLabels(inst.Name),
	}}
	replicas := replicasOrDefault(inst.Spec.Replicas)
	desired.Spec.Replicas = &replicas
	desired.Spec.Selector = &metav1.LabelSelector{MatchLabels: serverLabels(inst.Name)}
	desired.Spec.Template = r.mcpPodTemplate(inst, args, hmac, krp)
	if err = controllerutil.SetControllerReference(inst, desired, r.Scheme); err != nil {
		return fmt.Errorf("deployment ownerRef: %w", err)
	}
	NormalizeDeployment(desired)

	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name:      desired.Name,
		Namespace: desired.Namespace,
	}}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, deploy, func() error {
		if deploy.Labels == nil {
			deploy.Labels = map[string]string{}
		}
		maps.Copy(deploy.Labels, desired.Labels)
		deploy.Spec = desired.Spec
		deploy.OwnerReferences = desired.OwnerReferences
		return nil
	})
	if err != nil {
		return fmt.Errorf("apply Deployment: %w", err)
	}
	return nil
}

func mcpServerArgs(inst *climcpv1alpha1.CliMcpInstance, overlay session.SandboxConfig) ([]string, error) {
	if _, err := session.ProxyURL(overlay.ProxyClusterIP); err != nil {
		return nil, fmt.Errorf("proxy service %s: %w", proxyName(inst.Name), err)
	}
	args := []string{
		"--transport", "http",
		"--stateless",
		"--address", mcpListenAddr,
		"--namespace", inst.Namespace,
		"--instance-name", inst.Name,
		"--sandbox-image", overlay.Image,
		"--hmac-key-file", hmacMountPath + "/" + hmacSecretKey,
		"--proxy-service", proxyName(inst.Name),
		"--proxy-cluster-ip", overlay.ProxyClusterIP,
		"--proxy-ca-secret", proxyCASecretName(inst.Name),
		"--sandbox-service-account", sandboxSAName(inst.Name),
		"--sandbox-cpu-request", overlay.CPURequest,
		"--sandbox-cpu-limit", overlay.CPULimit,
		"--sandbox-memory-request", overlay.MemoryRequest,
		"--sandbox-memory-limit", overlay.MemoryLimit,
	}
	if _, ok := effectiveKubeconfigSecretName(inst); ok {
		args = append(args, "--dummy-kubeconfig-configmap", proxyName(inst.Name))
	}
	if overlay.ImagePullPolicy != "" {
		args = append(args, "--sandbox-image-pull-policy", string(overlay.ImagePullPolicy))
	}
	if len(overlay.Env) > 0 {
		raw, err := json.Marshal(overlay.Env)
		if err != nil {
			return nil, fmt.Errorf("marshal spec.sandbox.env: %w", err)
		}
		args = append(args, "--sandbox-env", string(raw))
	}
	return args, nil
}

func (r *CliMcpInstanceReconciler) mcpPodTemplate(inst *climcpv1alpha1.CliMcpInstance, args []string, hmac *corev1.Secret, krp *corev1.ConfigMap) corev1.PodTemplateSpec {
	runAsNonRoot := true
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels: serverPodLabels(inst.Name),
			Annotations: map[string]string{
				hmacRVAnnotation: hmac.ResourceVersion,
				krpRVAnnotation:  krp.ResourceVersion,
			},
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: childName(inst.Name),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &runAsNonRoot,
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{
				r.mcpContainer(inst, args),
				kubeRBACProxyContainer(r.Images.KubeRBACProxy),
			},
			Volumes: []corev1.Volume{
				{
					Name: hmacVolumeName,
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: hmacSecretName(inst.Name),
							Items: []corev1.KeyToPath{{
								Key:  hmacSecretKey,
								Path: hmacSecretKey,
							}},
						},
					},
				},
				{
					Name: tlsVolumeName,
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName: tlsSecretName(inst.Name),
						},
					},
				},
				{
					Name: krpVolumeName,
					VolumeSource: corev1.VolumeSource{
						ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: krpConfigMapName(inst.Name),
							},
							Items: []corev1.KeyToPath{{
								Key:  krpConfigKey,
								Path: krpConfigKey,
							}},
						},
					},
				},
			},
		},
	}
}

func (r *CliMcpInstanceReconciler) mcpContainer(inst *climcpv1alpha1.CliMcpInstance, args []string) corev1.Container {
	allowPrivEsc := false
	c := corev1.Container{
		Name:  serverContainerName,
		Image: r.Images.Server,
		Args:  args,
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivEsc,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
		VolumeMounts: []corev1.VolumeMount{{
			Name:      hmacVolumeName,
			MountPath: hmacMountPath,
			ReadOnly:  true,
		}},
		ReadinessProbe: loopbackLiveProbe(2),
		LivenessProbe:  loopbackLiveProbe(15),
	}
	if inst.Spec.ServerContainer != nil {
		c.Resources = inst.Spec.ServerContainer.Resources
		c.ImagePullPolicy = inst.Spec.ServerContainer.ImagePullPolicy
	}
	return c
}

func loopbackLiveProbe(initialDelay int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"/bin/sh", "-c", "echo GET /live >/dev/tcp/127.0.0.1/8080"},
			},
		},
		InitialDelaySeconds: initialDelay,
		TimeoutSeconds:      2,
		PeriodSeconds:       10,
	}
}

func kubeRBACProxyContainer(image string) corev1.Container {
	allowPrivEsc := false
	https := intstr.FromString("https")
	return corev1.Container{
		Name:  proxyContainerName,
		Image: image,
		Args: []string{
			"--secure-listen-address=0.0.0.0:8443",
			"--upstream=http://127.0.0.1:8080/",
			"--tls-cert-file=" + tlsMountPath + "/tls.crt",
			"--tls-private-key-file=" + tlsMountPath + "/tls.key",
			"--allow-paths=/mcp,/metrics,/live,/health,/sessions,/sessions/*",
			"--config-file=" + krpMountPath + "/" + krpConfigKey,
		},
		Ports: []corev1.ContainerPort{{
			Name:          "https",
			ContainerPort: proxyPort,
			Protocol:      corev1.ProtocolTCP,
		}},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: &allowPrivEsc,
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
		VolumeMounts: []corev1.VolumeMount{
			{
				Name:      tlsVolumeName,
				MountPath: tlsMountPath,
				ReadOnly:  true,
			},
			{
				Name:      krpVolumeName,
				MountPath: krpMountPath,
				ReadOnly:  true,
			},
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				TCPSocket: &corev1.TCPSocketAction{Port: https},
			},
			InitialDelaySeconds: 2,
			PeriodSeconds:       10,
		},
		LivenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				TCPSocket: &corev1.TCPSocketAction{Port: https},
			},
			InitialDelaySeconds: 15,
			PeriodSeconds:       20,
		},
	}
}
