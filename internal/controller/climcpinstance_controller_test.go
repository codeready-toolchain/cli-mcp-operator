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
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	climcpv1alpha1 "github.com/codeready-toolchain/cli-mcp-operator/api/v1alpha1"
	"github.com/codeready-toolchain/cli-mcp-operator/pkg/session"
)

var _ = Describe("CliMcpInstance Controller", func() {
	var (
		ctx        context.Context
		ns         *corev1.Namespace
		reconciler *CliMcpInstanceReconciler
		nn         types.NamespacedName
	)

	BeforeEach(func() {
		ctx = context.Background()
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			GenerateName: "climcp-test-",
		}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		nn = types.NamespacedName{Name: "oc", Namespace: ns.Name}
		reconciler = &CliMcpInstanceReconciler{
			Client:      k8sClient,
			APIReader:   k8sClient,
			Scheme:      k8sClient.Scheme(),
			Images:      testImages(),
			OnOpenShift: false,
		}
	})

	AfterEach(func() {
		var list climcpv1alpha1.CliMcpInstanceList
		if err := k8sClient.List(ctx, &list, client.InNamespace(ns.Name)); err == nil {
			for i := range list.Items {
				key := client.ObjectKeyFromObject(&list.Items[i])
				inst := &climcpv1alpha1.CliMcpInstance{}
				if err := k8sClient.Get(ctx, key, inst); err != nil {
					continue
				}
				inst.Finalizers = nil
				_ = k8sClient.Update(ctx, inst)
				_ = k8sClient.Delete(ctx, inst)
			}
		}
		_ = k8sClient.Delete(ctx, ns)
		_ = k8sClient.Delete(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: authDelegatorCRBName}})
	})

	It("applies children, generate-once HMAC, and goes Ready when admin secrets are valid", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstance(ctx, nn)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		hmac := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: hmacSecretName("oc"), Namespace: ns.Name}, hmac)).To(Succeed())
		Expect(secretKeyNonEmpty(hmac, hmacSecretKey)).To(BeTrue())
		firstKey := string(hmac.Data[hmacSecretKey])

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, &corev1.ServiceAccount{})).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sandboxSAName("oc"), Namespace: ns.Name}, &corev1.ServiceAccount{})).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clientSAName("oc"), Namespace: ns.Name}, &corev1.ServiceAccount{})).To(Succeed())
		mcpSvc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, mcpSvc)).To(Succeed())
		Expect(mcpSvc.Labels).To(Equal(serverLabels("oc")))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sandboxSAName("oc"), Namespace: ns.Name}, &networkingv1.NetworkPolicy{})).To(Succeed())

		role := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, role)).To(Succeed())
		var secretVerbs []string
		for _, rule := range role.Rules {
			for _, res := range rule.Resources {
				if res == "secrets" {
					secretVerbs = rule.Verbs
				}
			}
		}
		Expect(secretVerbs).To(ConsistOf("create", "delete"))

		clientRole := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clientSAName("oc"), Namespace: ns.Name}, clientRole)).To(Succeed())
		Expect(clientRole.Rules).To(Equal(clientRoleRules("oc")))
		Expect(clientRole.OwnerReferences).To(HaveLen(1))
		Expect(clientRole.OwnerReferences[0].Name).To(Equal("oc"))
		Expect(clientRole.OwnerReferences[0].Kind).To(Equal("CliMcpInstance"))

		clientRB := &rbacv1.RoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clientSAName("oc"), Namespace: ns.Name}, clientRB)).To(Succeed())
		Expect(clientRB.RoleRef.Name).To(Equal(clientSAName("oc")))
		Expect(clientRB.Subjects).To(Equal([]rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Name:      clientSAName("oc"),
			Namespace: ns.Name,
		}}))
		Expect(clientRB.OwnerReferences).To(HaveLen(1))
		Expect(clientRB.OwnerReferences[0].Name).To(Equal("oc"))
		Expect(clientRB.OwnerReferences[0].Kind).To(Equal("CliMcpInstance"))
		Expect(clientRB.OwnerReferences[0].Controller).NotTo(BeNil())
		Expect(*clientRB.OwnerReferences[0].Controller).To(BeTrue())

		krp := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: krpConfigMapName("oc"), Namespace: ns.Name}, krp)).To(Succeed())
		Expect(krp.Data).To(HaveKey(krpConfigKey))
		Expect(krp.Data[krpConfigKey]).To(ContainSubstring("subresource: mcp"))
		Expect(krp.Data[krpConfigKey]).To(ContainSubstring("name: oc"))

		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		args := deploy.Spec.Template.Spec.Containers[0].Args
		Expect(args).NotTo(ContainElement("--warm-pool-size"))
		Expect(args).NotTo(ContainElement("--idle-timeout"))
		Expect(args).To(ContainElement("--instance-name"))
		Expect(args).To(ContainElement("--proxy-service"))
		Expect(args).To(ContainElement("--proxy-cluster-ip"))
		Expect(args).To(ContainElement("--proxy-ca-secret"))
		proxySvc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyName("oc"), Namespace: ns.Name}, proxySvc)).To(Succeed())
		Expect(net.ParseIP(proxySvc.Spec.ClusterIP)).NotTo(BeNil())
		Expect(args).To(ContainElement(proxySvc.Spec.ClusterIP))
		Expect(args).NotTo(ContainElement("--kubeconfig-secret"))
		Expect(*deploy.Spec.Replicas).To(Equal(int32(1)))
		proxy := deploy.Spec.Template.Spec.Containers[1]
		Expect(proxy.Args).To(ContainElement("--config-file=" + krpMountPath + "/" + krpConfigKey))
		Expect(proxy.Args).To(ContainElement("--allow-paths=/mcp,/metrics,/live,/health,/sessions,/sessions/*"))
		Expect(proxy.VolumeMounts).To(ContainElement(corev1.VolumeMount{
			Name:      krpVolumeName,
			MountPath: krpMountPath,
			ReadOnly:  true,
		}))
		var krpVol *corev1.Volume
		for i := range deploy.Spec.Template.Spec.Volumes {
			if deploy.Spec.Template.Spec.Volumes[i].Name == krpVolumeName {
				krpVol = &deploy.Spec.Template.Spec.Volumes[i]
				break
			}
		}
		Expect(krpVol).NotTo(BeNil())
		Expect(krpVol.ConfigMap).NotTo(BeNil())
		Expect(krpVol.ConfigMap.Name).To(Equal(krpConfigMapName("oc")))
		Expect(deploy.Spec.Template.Annotations[krpRVAnnotation]).To(Equal(krp.ResourceVersion))
		Expect(deploy.Spec.Template.Annotations[hmacRVAnnotation]).To(Equal(hmac.ResourceVersion))

		crb := &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: authDelegatorCRBName}, crb)).To(Succeed())
		Expect(crb.RoleRef).To(Equal(authDelegatorRoleRef()))
		Expect(crb.OwnerReferences).To(BeEmpty())
		Expect(crb.Subjects).To(ContainElement(mcpSASubject("oc", ns.Name)))

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: hmacSecretName("oc"), Namespace: ns.Name}, hmac)).To(Succeed())
		Expect(string(hmac.Data[hmacSecretKey])).To(Equal(firstKey))

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			inst := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
			cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(inst.Status.WarmPoolDesired).To(Equal(int32(0)))
			g.Expect(inst.Status.WarmPoolReady).To(Equal(int32(0)))
			g.Expect(inst.Status.ResolvedSandboxImage).To(Equal(testImages().Sandbox))
			g.Expect(inst.Status.ClientServiceAccount).To(Equal(clientSAName("oc")))
		}).Should(Succeed())

		deploy = &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		gen := deploy.Generation
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		Expect(deploy.Generation).To(Equal(gen))

		Expect(k8sClient.Delete(ctx, &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: authDelegatorCRBName}})).To(Succeed())
		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(managedResyncInterval))
		crb = &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: authDelegatorCRBName}, crb)).To(Succeed())
		Expect(crb.Subjects).To(ContainElement(mcpSASubject("oc", ns.Name)))
	})

	It("sets SecretsNotFound when kubeconfig is missing", func() {
		createTLSSecret(ctx, ns.Name)
		createInstance(ctx, nn)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonSecretsNotFound))
		Expect(inst.Status.ClientServiceAccount).To(Equal(clientSAName("oc")))
	})

	It("sets SecretKeysInvalid for empty kubeconfig and HMAC keys", func() {
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: kubeconfigSecretName("oc"), Namespace: ns.Name},
			Data:       map[string][]byte{kubeconfigDataKey: []byte("  ")},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: hmacSecretName("oc"), Namespace: ns.Name},
			Data:       map[string][]byte{hmacSecretKey: []byte("")},
		})).To(Succeed())
		createTLSSecret(ctx, ns.Name)
		createInstance(ctx, nn)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		hmac := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: hmacSecretName("oc"), Namespace: ns.Name}, hmac)).To(Succeed())
		Expect(secretKeyNonEmpty(hmac, hmacSecretKey)).To(BeFalse())

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonSecretKeysInvalid))
	})

	It("sets SecretKeysInvalid for empty TLS keys on generic Kubernetes", func() {
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: kubeconfigSecretName("oc"), Namespace: ns.Name},
			Data:       map[string][]byte{kubeconfigDataKey: []byte(tokenKubeconfig)},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: tlsSecretName("oc"), Namespace: ns.Name},
			Type:       corev1.SecretTypeTLS,
			Data: map[string][]byte{
				tlsCertKey: []byte(""),
				tlsKeyKey:  []byte("key"),
			},
		})).To(Succeed())
		createInstance(ctx, nn)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonSecretKeysInvalid))
	})

	It("GCs idle assigned sessions, skips unassigned pool pods, and requeues remaining", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstanceWithPool(ctx, nn, 1)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		poolPods := listUnassignedSandbox(ctx, ns.Name)
		Expect(poolPods).To(HaveLen(1))
		poolName := poolPods[0].Name
		staleActivity := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
		poolPods[0].Annotations[session.AnnotationLastActivity] = staleActivity
		poolPods[0].Annotations[session.AnnotationCreatedAt] = staleActivity
		Expect(k8sClient.Update(ctx, &poolPods[0])).To(Succeed())

		now := time.Now().UTC()
		idle := sandboxPodObject(ns.Name, "idle-pod", "idle-sess", now.Add(-time.Hour), now.Add(-time.Hour))
		Expect(k8sClient.Create(ctx, idle)).To(Succeed())
		Expect(k8sClient.Create(ctx, sessionSecret(ns.Name, "idle-sess"))).To(Succeed())

		fresh := sandboxPodObject(ns.Name, "fresh-pod", "fresh-sess", now, now)
		Expect(k8sClient.Create(ctx, fresh)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))

		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "idle-pod", Namespace: ns.Name}, &corev1.Pod{}))).To(BeTrue())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: session.AuthSecretName("idle-sess"), Namespace: ns.Name}, &corev1.Secret{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "fresh-pod", Namespace: ns.Name}, &corev1.Pod{})).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: poolName, Namespace: ns.Name}, &corev1.Pod{})).To(Succeed())
	})

	It("finalizer scales MCP to 0, waits for server pods, then deletes sandboxes", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstance(ctx, nn)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		serverPod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "mcp-server",
				Namespace: ns.Name,
				Labels:    serverLabels("oc"),
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "pause"}}},
		}
		Expect(k8sClient.Create(ctx, serverPod)).To(Succeed())
		sess := sandboxPodObject(ns.Name, "sess-pod", "sess-1", time.Now(), time.Now())
		Expect(k8sClient.Create(ctx, sess)).To(Succeed())
		Expect(k8sClient.Create(ctx, sessionSecret(ns.Name, "sess-1"))).To(Succeed())

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		Expect(k8sClient.Delete(ctx, inst)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		Expect(*deploy.Spec.Replicas).To(Equal(int32(0)))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "sess-pod", Namespace: ns.Name}, &corev1.Pod{})).To(Succeed())

		Expect(k8sClient.Delete(ctx, serverPod)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "sess-pod", Namespace: ns.Name}, &corev1.Pod{}))).To(BeTrue())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		err = k8sClient.Get(ctx, nn, inst)
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: kubeconfigSecretName("oc"), Namespace: ns.Name}, &corev1.Secret{})).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: tlsSecretName("oc"), Namespace: ns.Name}, &corev1.Secret{})).To(Succeed())

		crb := &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: authDelegatorCRBName}, crb)).To(Succeed())
		Expect(crb.Subjects).To(BeEmpty())
	})

	It("sets ChildrenNotReady when auth-delegator CRB has a foreign roleRef", func() {
		Expect(k8sClient.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: authDelegatorCRBName},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     "not-auth-delegator",
			},
		})).To(Succeed())
		createAdminSecrets(ctx, ns.Name)
		createInstance(ctx, nn)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring(errAuthDelegatorRoleRef.Error()))

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonChildrenNotReady))
		Expect(inst.Status.ClientServiceAccount).To(Equal(clientSAName("oc")))

		crb := &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: authDelegatorCRBName}, crb)).To(Succeed())
		Expect(crb.RoleRef.Name).To(Equal("not-auth-delegator"))
	})

	It("lets a manager-role SA create the auth-delegator CRB but not update a different name", func() {
		managerRules := loadRoleYAML(GinkgoTB(), filepath.Join("..", "..", "config", "rbac", "role.yaml"))
		opRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-manager-role"},
			Rules:      managerRules.Rules,
		}
		Expect(k8sClient.Create(ctx, opRole)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, opRole) })

		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
			Name:      "manager",
			Namespace: ns.Name,
		}}
		Expect(k8sClient.Create(ctx, sa)).To(Succeed())

		saCRB := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-manager"},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     opRole.Name,
			},
			Subjects: []rbacv1.Subject{{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      sa.Name,
				Namespace: ns.Name,
			}},
		}
		Expect(k8sClient.Create(ctx, saCRB)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, saCRB) })

		other := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-other-crb"},
			RoleRef:    authDelegatorRoleRef(),
			Subjects:   []rbacv1.Subject{mcpSASubject("other", ns.Name)},
		}
		Expect(k8sClient.Create(ctx, other)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, other) })

		impCfg := rest.CopyConfig(cfg)
		impCfg.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:" + ns.Name + ":" + sa.Name,
			Groups: []string{
				"system:serviceaccounts",
				"system:serviceaccounts:" + ns.Name,
				"system:authenticated",
			},
		}
		asOperator, err := client.New(impCfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())

		expectForbidden := func(err error) {
			GinkgoHelper()
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsForbidden(err)).To(BeTrue())
		}

		created := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: authDelegatorCRBName},
			RoleRef:    authDelegatorRoleRef(),
			Subjects:   []rbacv1.Subject{mcpSASubject("oc", ns.Name)},
		}
		Expect(asOperator.Create(ctx, created)).To(Succeed())
		Expect(asOperator.Get(ctx, types.NamespacedName{Name: authDelegatorCRBName}, created)).To(Succeed())
		created.Subjects = []rbacv1.Subject{mcpSASubject("aws", ns.Name)}
		Expect(asOperator.Update(ctx, created)).To(Succeed())

		// Unscoped create can mint extra auth-delegator CRBs; bind still blocks other ClusterRoles.
		extra := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-extra-auth-delegator"},
			RoleRef:    authDelegatorRoleRef(),
			Subjects:   []rbacv1.Subject{mcpSASubject("extra", ns.Name)},
		}
		Expect(asOperator.Create(ctx, extra)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, extra) })

		expectForbidden(asOperator.Create(ctx, &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-cluster-admin"},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     "cluster-admin",
			},
			Subjects: []rbacv1.Subject{mcpSASubject("oc", ns.Name)},
		}))

		expectForbidden(asOperator.Get(ctx, types.NamespacedName{Name: other.Name}, &rbacv1.ClusterRoleBinding{}))
		other.Subjects = []rbacv1.Subject{mcpSASubject("aws", ns.Name)}
		expectForbidden(asOperator.Update(ctx, other))
		expectForbidden(asOperator.Delete(ctx, created))

		var list rbacv1.ClusterRoleBindingList
		expectForbidden(asOperator.List(ctx, &list))
	})

	It("lets a manager-role SA apply the client Role without RBAC escalation", func() {
		managerRules := loadRoleYAML(GinkgoTB(), filepath.Join("..", "..", "config", "rbac", "role.yaml"))
		nsRules := loadRoleYAML(GinkgoTB(), filepath.Join("..", "..", "config", "rbac", "namespaced_role.yaml"))

		opRole := &rbacv1.ClusterRole{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-manager-role-mcp"},
			Rules:      managerRules.Rules,
		}
		Expect(k8sClient.Create(ctx, opRole)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, opRole) })

		childRole := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-manager-namespaced", Namespace: ns.Name},
			Rules:      nsRules.Rules,
		}
		Expect(k8sClient.Create(ctx, childRole)).To(Succeed())

		sa := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
			Name:      "manager-mcp",
			Namespace: ns.Name,
		}}
		Expect(k8sClient.Create(ctx, sa)).To(Succeed())

		saCRB := &rbacv1.ClusterRoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-manager-mcp"},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "ClusterRole",
				Name:     opRole.Name,
			},
			Subjects: []rbacv1.Subject{{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      sa.Name,
				Namespace: ns.Name,
			}},
		}
		Expect(k8sClient.Create(ctx, saCRB)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, saCRB) })

		saRB := &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: ns.Name + "-manager-mcp", Namespace: ns.Name},
			RoleRef: rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     "Role",
				Name:     childRole.Name,
			},
			Subjects: []rbacv1.Subject{{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      sa.Name,
				Namespace: ns.Name,
			}},
		}
		Expect(k8sClient.Create(ctx, saRB)).To(Succeed())

		impCfg := rest.CopyConfig(cfg)
		impCfg.Impersonate = rest.ImpersonationConfig{
			UserName: "system:serviceaccount:" + ns.Name + ":" + sa.Name,
			Groups: []string{
				"system:serviceaccounts",
				"system:serviceaccounts:" + ns.Name,
				"system:authenticated",
			},
		}
		asOperator, err := client.New(impCfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())

		created := &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: clientSAName("oc"), Namespace: ns.Name},
			Rules:      clientRoleRules("oc"),
		}
		Expect(asOperator.Create(ctx, created)).To(Succeed())
	})

	It("isolates client RBAC and kube-rbac-proxy config across instances", func() {
		awsNN := types.NamespacedName{Name: "aws", Namespace: ns.Name}
		createAdminSecretsFor(ctx, ns.Name, "oc")
		createAdminSecretsFor(ctx, ns.Name, "aws")
		createInstance(ctx, nn)
		createInstance(ctx, awsNN)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: awsNN})
		Expect(err).NotTo(HaveOccurred())

		ocRole := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clientSAName("oc"), Namespace: ns.Name}, ocRole)).To(Succeed())
		Expect(ocRole.Rules).To(Equal(clientRoleRules("oc")))
		awsRole := &rbacv1.Role{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clientSAName("aws"), Namespace: ns.Name}, awsRole)).To(Succeed())
		Expect(awsRole.Rules).To(Equal(clientRoleRules("aws")))
		Expect(awsRole.Rules[0].ResourceNames).NotTo(Equal(ocRole.Rules[0].ResourceNames))

		ocKRP := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: krpConfigMapName("oc"), Namespace: ns.Name}, ocKRP)).To(Succeed())
		awsKRP := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: krpConfigMapName("aws"), Namespace: ns.Name}, awsKRP)).To(Succeed())
		Expect(ocKRP.Data[krpConfigKey]).To(ContainSubstring("name: oc"))
		Expect(awsKRP.Data[krpConfigKey]).To(ContainSubstring("name: aws"))
		Expect(ocKRP.Data[krpConfigKey]).NotTo(Equal(awsKRP.Data[krpConfigKey]))

		ocDeploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, ocDeploy)).To(Succeed())
		awsDeploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("aws"), Namespace: ns.Name}, awsDeploy)).To(Succeed())
		Expect(krpVolumeConfigMapName(ocDeploy)).To(Equal(krpConfigMapName("oc")))
		Expect(krpVolumeConfigMapName(awsDeploy)).To(Equal(krpConfigMapName("aws")))

		crb := &rbacv1.ClusterRoleBinding{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: authDelegatorCRBName}, crb)).To(Succeed())
		Expect(crb.Subjects).To(ConsistOf(mcpSASubject("aws", ns.Name), mcpSASubject("oc", ns.Name)))

		// kube-rbac-proxy SARs the ConfigMap ResourceAttributes (including name) for
		// get/create/delete. resourceNames still scopes create when the SAR carries a name.
		authz, err := kubernetes.NewForConfig(cfg)
		Expect(err).NotTo(HaveOccurred())
		ocRA := krpResourceAttributesFromCM(ocKRP)
		awsRA := krpResourceAttributesFromCM(awsKRP)
		for _, verb := range ocRole.Rules[0].Verbs {
			Expect(clientMCPAccess(ctx, authz, ns.Name, "oc", ocRA, verb, ocRA.Name, ocRA.Subresource).Allowed).To(BeTrue(), "oc %s oc", verb)
			Expect(clientMCPAccess(ctx, authz, ns.Name, "aws", awsRA, verb, awsRA.Name, awsRA.Subresource).Allowed).To(BeTrue(), "aws %s aws", verb)
			Expect(clientMCPAccess(ctx, authz, ns.Name, "oc", awsRA, verb, awsRA.Name, awsRA.Subresource).Allowed).To(BeFalse(), "oc %s aws", verb)
			Expect(clientMCPAccess(ctx, authz, ns.Name, "aws", ocRA, verb, ocRA.Name, ocRA.Subresource).Allowed).To(BeFalse(), "aws %s oc", verb)
		}
		Expect(clientMCPAccess(ctx, authz, ns.Name, "oc", ocRA, "create", "", ocRA.Subresource).Allowed).To(BeFalse())
		Expect(clientMCPAccess(ctx, authz, ns.Name, "oc", ocRA, "get", ocRA.Name, "").Allowed).To(BeFalse())
	})

	It("restores a mutated kube-rbac-proxy ConfigMap and rolls the Deployment", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstance(ctx, nn)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		krp := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: krpConfigMapName("oc"), Namespace: ns.Name}, krp)).To(Succeed())
		wantYAML, err := krpConfigYAML(&climcpv1alpha1.CliMcpInstance{
			ObjectMeta: metav1.ObjectMeta{Name: "oc", Namespace: ns.Name},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(krp.Data[krpConfigKey]).To(Equal(wantYAML))
		oldRV := krp.ResourceVersion

		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		oldGen := deploy.Generation
		Expect(deploy.Spec.Template.Annotations[krpRVAnnotation]).To(Equal(oldRV))

		krp.Data[krpConfigKey] = "tampered: true\n"
		Expect(k8sClient.Update(ctx, krp)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: krpConfigMapName("oc"), Namespace: ns.Name}, krp)).To(Succeed())
		Expect(krp.Data[krpConfigKey]).To(Equal(wantYAML))
		Expect(krp.ResourceVersion).NotTo(Equal(oldRV))

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		Expect(deploy.Spec.Template.Annotations[krpRVAnnotation]).To(Equal(krp.ResourceVersion))
		Expect(deploy.Generation).To(BeNumerically(">", oldGen))
	})

	It("rejects CR names longer than 44 characters", func() {
		inst := &climcpv1alpha1.CliMcpInstance{
			ObjectMeta: metav1.ObjectMeta{
				Name:      strings.Repeat("a", 45),
				Namespace: ns.Name,
			},
			Spec: climcpv1alpha1.CliMcpInstanceSpec{Proxy: kubernetesProxySpec()},
		}
		err := k8sClient.Create(ctx, inst)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("44"))
	})

	It("sets serving-cert annotation on OpenShift and does not require TLS for Ready", func() {
		reconciler.OnOpenShift = true
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: kubeconfigSecretName("oc"), Namespace: ns.Name},
			Data:       map[string][]byte{kubeconfigDataKey: []byte(tokenKubeconfig)},
		})).To(Succeed())
		createInstance(ctx, nn)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		svc := &corev1.Service{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, svc)).To(Succeed())
		Expect(svc.Annotations[openshiftServingCertAnnotation]).To(Equal(tlsSecretName("oc")))

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			inst := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
			cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).Should(Succeed())
	})

	It("rejects secretKeyRef and configMapKeyRef on spec.sandbox.env", func() {
		for _, env := range []corev1.EnvVar{
			{
				Name: "LEAKED_KUBECONFIG",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "cli-mcp-oc-kubeconfig"},
						Key:                  "kubeconfig",
					},
				},
			},
			{
				Name: "LEAKED_CONFIG",
				ValueFrom: &corev1.EnvVarSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "app-config"},
						Key:                  "region",
					},
				},
			},
		} {
			inst := &climcpv1alpha1.CliMcpInstance{
				ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
				Spec: climcpv1alpha1.CliMcpInstanceSpec{
					Proxy: kubernetesProxySpec(),
					Sandbox: climcpv1alpha1.SandboxSpec{
						Env: []corev1.EnvVar{env},
					},
				},
			}
			err := k8sClient.Create(ctx, inst)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("secretKeyRef or configMapKeyRef"))
		}
	})

	It("reaches Ready with literal env and fieldRef", func() {
		createAdminSecrets(ctx, ns.Name)
		inst := &climcpv1alpha1.CliMcpInstance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: climcpv1alpha1.CliMcpInstanceSpec{
				Replicas: 1,
				Proxy:    kubernetesProxySpec(),
				Sandbox: climcpv1alpha1.SandboxSpec{
					IdleTimeout:  metav1.Duration{Duration: 30 * time.Minute},
					WarmPoolSize: 0,
					Env: []corev1.EnvVar{
						{Name: "AWS_REGION", Value: "us-east-1"},
						{
							Name: "POD_NAMESPACE",
							ValueFrom: &corev1.EnvVarSource{
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
							},
						},
					},
				},
			},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		Expect(deploy.Spec.Template.Spec.Containers[0].Args).To(ContainElement(ContainSubstring(`"name":"AWS_REGION"`)))
		Expect(deploy.Spec.Template.Spec.Containers[0].Args).To(ContainElement(ContainSubstring(`"fieldPath":"metadata.namespace"`)))

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			got := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).Should(Succeed())
	})

	It("maintains warmPoolSize, skips claimed pods, and does not flap Ready", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstanceWithPool(ctx, nn, 2)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		deploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		gen := deploy.Generation

		unassigned := listUnassignedSandbox(ctx, ns.Name)
		Expect(unassigned).To(HaveLen(2))
		for i := range unassigned {
			Expect(unassigned[i].Labels).NotTo(HaveKey(session.LabelSessionID))
			Expect(unassigned[i].Annotations[sandboxOverlayAnnotation]).NotTo(BeEmpty())
			Expect(unassigned[i].OwnerReferences).NotTo(BeEmpty())
			for _, env := range unassigned[i].Spec.Containers[0].Env {
				Expect(env.Name).NotTo(Equal("SANDBOX_AUTH_TOKEN"))
			}
			markPodReady(ctx, &unassigned[i])
		}

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			inst := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
			cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(inst.Status.WarmPoolDesired).To(Equal(int32(2)))
			g.Expect(inst.Status.WarmPoolReady).To(Equal(int32(2)))
			warm := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionWarmPoolReady)
			g.Expect(warm).NotTo(BeNil())
			g.Expect(warm.Status).To(Equal(metav1.ConditionTrue))
		}).Should(Succeed())

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		Expect(deploy.Generation).To(Equal(gen))

		claimed := listUnassignedSandbox(ctx, ns.Name)[0]
		claimed.Labels[session.LabelSessionID] = "claimed-sess"
		Expect(k8sClient.Update(ctx, &claimed)).To(Succeed())

		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(BeNumerically(">", 4*time.Minute))
		Expect(result.RequeueAfter).To(BeNumerically("<=", poolReplenishDeadline))

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(inst.Status.WarmPoolReady).To(BeNumerically("<", inst.Status.WarmPoolDesired))
		warm := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionWarmPoolReady)
		Expect(warm).NotTo(BeNil())
		Expect(warm.Status).To(Equal(metav1.ConditionFalse))

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: claimed.Name, Namespace: ns.Name}, &corev1.Pod{})).To(Succeed())
		Expect(listUnassignedSandbox(ctx, ns.Name)).To(HaveLen(2))

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: childName("oc"), Namespace: ns.Name}, deploy)).To(Succeed())
		Expect(deploy.Generation).To(Equal(gen))
	})

	It("trims surplus oldest first and leaves assigned pods on overlay hash change", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstanceWithPool(ctx, nn, 1)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		oldestName := listUnassignedSandbox(ctx, ns.Name)[0].Name

		time.Sleep(time.Second)
		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		inst.Spec.Sandbox.WarmPoolSize = 2
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(listUnassignedSandbox(ctx, ns.Name)).To(HaveLen(2))

		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		inst.Spec.Sandbox.WarmPoolSize = 1
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		remaining := listUnassignedSandbox(ctx, ns.Name)
		Expect(remaining).To(HaveLen(1))
		Expect(remaining[0].Name).NotTo(Equal(oldestName))
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: oldestName, Namespace: ns.Name}, &corev1.Pod{}))).To(BeTrue())

		extra := sandboxPodObject(ns.Name, "extra-unassigned", "", time.Now(), time.Now())
		delete(extra.Labels, session.LabelSessionID)
		Expect(k8sClient.Create(ctx, extra)).To(Succeed())

		assigned := sandboxPodObject(ns.Name, "assigned-keep", "keep-sess", time.Now(), time.Now())
		Expect(k8sClient.Create(ctx, assigned)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "extra-unassigned", Namespace: ns.Name}, &corev1.Pod{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "assigned-keep", Namespace: ns.Name}, &corev1.Pod{})).To(Succeed())
		Expect(listUnassignedSandbox(ctx, ns.Name)).To(HaveLen(1))

		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		inst.Spec.Sandbox.Image = "example.com/cli-mcp-sandbox:other"
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())

		before := listUnassignedSandbox(ctx, ns.Name)
		Expect(before).To(HaveLen(1))
		oldName := before[0].Name

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: oldName, Namespace: ns.Name}, &corev1.Pod{}))).To(BeTrue())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "assigned-keep", Namespace: ns.Name}, &corev1.Pod{})).To(Succeed())
		replaced := listUnassignedSandbox(ctx, ns.Name)
		Expect(replaced).To(HaveLen(1))
		Expect(replaced[0].Name).NotTo(Equal(oldName))
		Expect(replaced[0].Spec.Containers[0].Image).To(Equal("example.com/cli-mcp-sandbox:other"))
	})

	It("clears Ready on overlay rebuild until the replacement pool is Ready", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstanceWithPool(ctx, nn, 1)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		unassigned := listUnassignedSandbox(ctx, ns.Name)
		Expect(unassigned).To(HaveLen(1))
		markPodReady(ctx, &unassigned[0])

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			inst := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
			cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).Should(Succeed())

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		inst.Spec.Sandbox.Image = "example.com/cli-mcp-sandbox:rebuilt"
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			got := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonWarmPoolNotReady))
		}).Should(Succeed())

		replaced := listUnassignedSandbox(ctx, ns.Name)
		Expect(replaced).To(HaveLen(1))
		Expect(replaced[0].Spec.Containers[0].Image).To(Equal("example.com/cli-mcp-sandbox:rebuilt"))
		markPodReady(ctx, &replaced[0])

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			got := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(got.Status.WarmPoolReady).To(Equal(int32(1)))
		}).Should(Succeed())
	})

	It("replaces a Failed pool pod and clears Ready", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstanceWithPool(ctx, nn, 1)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		unassigned := listUnassignedSandbox(ctx, ns.Name)
		Expect(unassigned).To(HaveLen(1))
		markPodReady(ctx, &unassigned[0])
		oldName := unassigned[0].Name

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			inst := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
			cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).Should(Succeed())

		failed := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: oldName, Namespace: ns.Name}, failed)).To(Succeed())
		failed.Status.Phase = corev1.PodFailed
		failed.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: corev1.ConditionFalse,
		}}
		Expect(k8sClient.Status().Update(ctx, failed)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonWarmPoolUnhealthy))
		replaced := listUnassignedSandbox(ctx, ns.Name)
		Expect(replaced).To(HaveLen(1))
		Expect(replaced[0].Name).NotTo(Equal(oldName))
	})

	It("does not go Ready until the warm pool is full on first Ready", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstanceWithPool(ctx, nn, 2)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			inst := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
			cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonWarmPoolNotReady))
		}).Should(Succeed())
	})

	It("does not go Ready until the pool is full after a size increase", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstanceWithPool(ctx, nn, 1)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		unassigned := listUnassignedSandbox(ctx, ns.Name)
		Expect(unassigned).To(HaveLen(1))
		markPodReady(ctx, &unassigned[0])

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			inst := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
			cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(inst.Status.WarmPoolDesired).To(Equal(int32(1)))
		}).Should(Succeed())

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		inst.Spec.Sandbox.WarmPoolSize = 2
		Expect(k8sClient.Update(ctx, inst)).To(Succeed())

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			got := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, got)).To(Succeed())
			g.Expect(got.Status.WarmPoolDesired).To(Equal(int32(2)))
			cond := meta.FindStatusCondition(got.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonWarmPoolNotReady))
		}).Should(Succeed())
		Expect(listUnassignedSandbox(ctx, ns.Name)).To(HaveLen(2))

		for _, pod := range listUnassignedSandbox(ctx, ns.Name) {
			p := pod
			markPodReady(ctx, &p)
		}

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			got := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(got.Status.WarmPoolReady).To(Equal(int32(2)))
		}).Should(Succeed())
	})

	It("replaces an ImagePullBackOff pool pod and clears Ready", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstanceWithPool(ctx, nn, 1)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		unassigned := listUnassignedSandbox(ctx, ns.Name)
		Expect(unassigned).To(HaveLen(1))
		markPodReady(ctx, &unassigned[0])
		oldName := unassigned[0].Name

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			inst := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
			cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).Should(Succeed())

		backoff := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: oldName, Namespace: ns.Name}, backoff)).To(Succeed())
		backoff.Status.Phase = corev1.PodPending
		backoff.Status.Conditions = []corev1.PodCondition{{
			Type:   corev1.PodReady,
			Status: corev1.ConditionFalse,
		}}
		backoff.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "sandbox",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason: session.WaitingImagePullBackOff,
			}},
		}}
		Expect(k8sClient.Status().Update(ctx, backoff)).To(Succeed())

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonWarmPoolUnhealthy))
		replaced := listUnassignedSandbox(ctx, ns.Name)
		Expect(replaced).To(HaveLen(1))
		Expect(replaced[0].Name).NotTo(Equal(oldName))
	})

	It("keeps a generate-once proxy CA and locks sandbox egress to this instance", func() {
		createAdminSecrets(ctx, ns.Name)
		createInstance(ctx, nn)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		ca := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyCASecretName("oc"), Namespace: ns.Name}, ca)).To(Succeed())
		Expect(ca.Data).To(HaveKey(caCertKey))
		Expect(ca.Data).To(HaveKey(caKeyKey))
		Expect(ca.OwnerReferences).To(HaveLen(1))
		firstCert := string(ca.Data[caCertKey])

		kube := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: kubeconfigSecretName("oc"), Namespace: ns.Name}, kube)).To(Succeed())
		Expect(kube.OwnerReferences).To(BeEmpty())

		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyName("oc"), Namespace: ns.Name}, &corev1.ServiceAccount{})).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyName("oc"), Namespace: ns.Name}, &corev1.Service{})).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyName("oc"), Namespace: ns.Name}, &networkingv1.NetworkPolicy{})).To(Succeed())

		proxyDeploy := &appsv1.Deployment{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyName("oc"), Namespace: ns.Name}, proxyDeploy)).To(Succeed())
		Expect(proxyDeploy.Spec.Strategy.RollingUpdate.MaxUnavailable.IntVal).To(Equal(int32(0)))
		Expect(proxyDeploy.Spec.Strategy.RollingUpdate.MaxSurge.IntVal).To(Equal(int32(1)))
		Expect(proxyDeploy.Spec.Template.Annotations).To(HaveKey(kubeconfigRVAnnotation))

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyName("oc"), Namespace: ns.Name}, cm)).To(Succeed())
		Expect(cm.Data).To(HaveKey(proxyConfigDataKey))
		Expect(cm.Data).To(HaveKey(kubeconfigDataKey))
		Expect(cm.Data[kubeconfigDataKey]).NotTo(ContainSubstring("test-token"))

		sandboxNP := &networkingv1.NetworkPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: sandboxSAName("oc"), Namespace: ns.Name}, sandboxNP)).To(Succeed())
		Expect(sandboxNP.Spec.PolicyTypes).To(ContainElement(networkingv1.PolicyTypeEgress))
		Expect(sandboxNP.Spec.PodSelector.MatchLabels).To(Equal(sandboxLabels("oc")))

		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyCASecretName("oc"), Namespace: ns.Name}, ca)).To(Succeed())
		Expect(string(ca.Data[caCertKey])).To(Equal(firstCert))
	})

	It("sets KubeconfigInvalid and does not write a dummy kubeconfig", func() {
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: kubeconfigSecretName("oc"), Namespace: ns.Name},
			Data:       map[string][]byte{kubeconfigDataKey: []byte("apiVersion: v1\nkind: Config\n")},
		})).To(Succeed())
		createTLSSecret(ctx, ns.Name)
		createInstance(ctx, nn)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		inst := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, inst)).To(Succeed())
		cond := meta.FindStatusCondition(inst.Status.Conditions, climcpv1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonKubeconfigInvalid))

		cm := &corev1.ConfigMap{}
		err = k8sClient.Get(ctx, types.NamespacedName{Name: proxyName("oc"), Namespace: ns.Name}, cm)
		if err == nil {
			Expect(cm.Data).NotTo(HaveKey(kubeconfigDataKey))
		} else {
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
		}
	})

	It("goes Ready for allowlist-only with no kubeconfig Secret and no dummy key", func() {
		inst := &climcpv1alpha1.CliMcpInstance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: climcpv1alpha1.CliMcpInstanceSpec{
				Replicas: 1,
				Proxy: climcpv1alpha1.ProxySpec{Targets: []climcpv1alpha1.ProxyTarget{{
					Type:    climcpv1alpha1.ProxyTargetAllowlist,
					Domains: []string{"example.com"},
				}}},
				Sandbox: climcpv1alpha1.SandboxSpec{
					IdleTimeout:  metav1.Duration{Duration: 30 * time.Minute},
					WarmPoolSize: 0,
				},
			},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())
		createTLSSecret(ctx, ns.Name)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: kubeconfigSecretName("oc"), Namespace: ns.Name}, &corev1.Secret{}))).To(BeTrue())
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyName("oc"), Namespace: ns.Name}, cm)).To(Succeed())
		Expect(cm.Data).To(HaveKey(proxyConfigDataKey))
		Expect(cm.Data).NotTo(HaveKey(kubeconfigDataKey))

		Eventually(func(g Gomega) {
			markInstanceDeploymentsAvailable(ctx, ns.Name)
			_, recErr := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			g.Expect(recErr).NotTo(HaveOccurred())
			got := &climcpv1alpha1.CliMcpInstance{}
			g.Expect(k8sClient.Get(ctx, nn, got)).To(Succeed())
			cond := meta.FindStatusCondition(got.Status.Conditions, climcpv1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		}).Should(Succeed())
	})

	It("does not create pool pods before proxy endpoints are ready", func() {
		createAdminSecrets(ctx, ns.Name)
		Expect(k8sClient.Delete(ctx, &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{Name: proxyName("oc"), Namespace: ns.Name},
		})).To(Succeed())
		createInstanceWithPool(ctx, nn, 1)
		result, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(proxyGateRetry))
		Expect(listUnassignedSandbox(ctx, ns.Name)).To(BeEmpty())

		createProxyEndpoints(ctx, ns.Name, "oc")
		_, err = reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())
		Expect(listUnassignedSandbox(ctx, ns.Name)).To(HaveLen(1))
	})

	It("routes valid allowlist domains and reports the ones it skips", func() {
		inst := &climcpv1alpha1.CliMcpInstance{
			ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
			Spec: climcpv1alpha1.CliMcpInstanceSpec{
				Proxy: climcpv1alpha1.ProxySpec{Targets: []climcpv1alpha1.ProxyTarget{{
					Type:    climcpv1alpha1.ProxyTargetAllowlist,
					Domains: []string{"example.com", "*.example.com", "https://quay.io"},
				}}},
			},
		}
		Expect(k8sClient.Create(ctx, inst)).To(Succeed())
		createTLSSecret(ctx, ns.Name)
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
		Expect(err).NotTo(HaveOccurred())

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: proxyName("oc"), Namespace: ns.Name}, cm)).To(Succeed())
		Expect(cm.Data[proxyConfigDataKey]).To(ContainSubstring("example.com:443"))
		Expect(cm.Data[proxyConfigDataKey]).NotTo(ContainSubstring("*"))
		Expect(cm.Data[proxyConfigDataKey]).NotTo(ContainSubstring("quay.io"))

		got := &climcpv1alpha1.CliMcpInstance{}
		Expect(k8sClient.Get(ctx, nn, got)).To(Succeed())
		cond := meta.FindStatusCondition(got.Status.Conditions, climcpv1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(climcpv1alpha1.ReasonProxyRoutesInvalid))
		Expect(cond.Message).To(ContainSubstring("*.example.com"))
		Expect(cond.Message).To(ContainSubstring("https://quay.io"))
	})

	It("admits literal proxy domains and rejects a second kubernetes target", func() {
		mk := func(name string, targets []climcpv1alpha1.ProxyTarget) *climcpv1alpha1.CliMcpInstance {
			return &climcpv1alpha1.CliMcpInstance{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns.Name},
				Spec:       climcpv1alpha1.CliMcpInstanceSpec{Proxy: climcpv1alpha1.ProxySpec{Targets: targets}},
			}
		}
		Expect(k8sClient.Create(ctx, mk("two-k", []climcpv1alpha1.ProxyTarget{
			{Type: climcpv1alpha1.ProxyTargetKubernetes},
			{Type: climcpv1alpha1.ProxyTargetKubernetes},
		}))).NotTo(Succeed())
		Expect(k8sClient.Create(ctx, mk("wild", []climcpv1alpha1.ProxyTarget{{
			Type:    climcpv1alpha1.ProxyTargetAllowlist,
			Domains: []string{"*.example.com"},
		}}))).To(Succeed())
		Expect(k8sClient.Create(ctx, mk("pair", []climcpv1alpha1.ProxyTarget{
			{Type: climcpv1alpha1.ProxyTargetKubernetes},
			{Type: climcpv1alpha1.ProxyTargetAllowlist, Domains: []string{"example.com"}},
		}))).To(Succeed())
		Expect(k8sClient.Create(ctx, mk("three", []climcpv1alpha1.ProxyTarget{
			{Type: climcpv1alpha1.ProxyTargetAllowlist, Domains: []string{"a.example.com"}},
			{Type: climcpv1alpha1.ProxyTargetAllowlist, Domains: []string{"b.example.com"}},
			{Type: climcpv1alpha1.ProxyTargetAllowlist, Domains: []string{"c.example.com"}},
		}))).NotTo(Succeed())
		Expect(k8sClient.Create(ctx, mk("full", []climcpv1alpha1.ProxyTarget{{
			Type:    climcpv1alpha1.ProxyTargetAllowlist,
			Domains: allowlistDomains(512),
		}}))).To(Succeed())
		Expect(k8sClient.Create(ctx, mk("over", []climcpv1alpha1.ProxyTarget{{
			Type:    climcpv1alpha1.ProxyTargetAllowlist,
			Domains: allowlistDomains(513),
		}}))).NotTo(Succeed())
		Expect(k8sClient.Create(ctx, mk("secname", []climcpv1alpha1.ProxyTarget{{
			Type:       climcpv1alpha1.ProxyTargetAllowlist,
			SecretName: "custom-kube",
			Domains:    []string{"example.com"},
		}}))).NotTo(Succeed())
		Expect(k8sClient.Create(ctx, mk("barehost", []climcpv1alpha1.ProxyTarget{{
			Type:    climcpv1alpha1.ProxyTargetAllowlist,
			Domains: []string{"api.example.com"},
		}}))).To(Succeed())
		Expect(k8sClient.Create(ctx, mk("ipv6", []climcpv1alpha1.ProxyTarget{{
			Type:    climcpv1alpha1.ProxyTargetAllowlist,
			Domains: []string{"[2001:db8::1]:443"},
		}}))).To(Succeed())
	})
})

func allowlistDomains(n int) []string {
	domains := make([]string, n)
	for i := range domains {
		domains[i] = "h" + strconv.Itoa(i) + ".example.com"
	}
	return domains
}

func testImages() Images {
	return Images{
		Server:        "example.com/cli-mcp-server:test",
		Sandbox:       "example.com/cli-mcp-sandbox:test",
		KubeRBACProxy: "example.com/kube-rbac-proxy:test",
		Proxy:         "example.com/cli-mcp-proxy:test",
	}
}

//nolint:gosec // G101: test kubeconfig token, not a live credential
const tokenKubeconfig = `apiVersion: v1
kind: Config
current-context: c1
clusters:
- name: c1
  cluster:
    server: https://api.example.com:6443
    certificate-authority-data: Y2EtMQ==
contexts:
- name: c1
  context:
    cluster: c1
    user: u1
users:
- name: u1
  user:
    token: test-token
`

func kubernetesProxySpec() climcpv1alpha1.ProxySpec {
	return climcpv1alpha1.ProxySpec{
		Targets: []climcpv1alpha1.ProxyTarget{{
			Type: climcpv1alpha1.ProxyTargetKubernetes,
		}},
	}
}

func createInstance(ctx context.Context, nn types.NamespacedName) {
	GinkgoHelper()
	createInstanceWithPool(ctx, nn, 0)
}

func createInstanceWithPool(ctx context.Context, nn types.NamespacedName, size int32) {
	GinkgoHelper()
	inst := &climcpv1alpha1.CliMcpInstance{
		ObjectMeta: metav1.ObjectMeta{Name: nn.Name, Namespace: nn.Namespace},
		Spec: climcpv1alpha1.CliMcpInstanceSpec{
			Replicas: 1,
			Proxy:    kubernetesProxySpec(),
			Sandbox: climcpv1alpha1.SandboxSpec{
				IdleTimeout:  metav1.Duration{Duration: 30 * time.Minute},
				WarmPoolSize: size,
			},
		},
	}
	Expect(k8sClient.Create(ctx, inst)).To(Succeed())
}

func listUnassignedSandbox(ctx context.Context, namespace string) []corev1.Pod {
	GinkgoHelper()
	var pods corev1.PodList
	Expect(k8sClient.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels(sandboxLabels("oc")))).To(Succeed())
	var out []corev1.Pod
	for i := range pods.Items {
		if _, assigned := pods.Items[i].Labels[session.LabelSessionID]; assigned {
			continue
		}
		if pods.Items[i].DeletionTimestamp != nil {
			continue
		}
		out = append(out, pods.Items[i])
	}
	return out
}

func markPodReady(ctx context.Context, pod *corev1.Pod) {
	GinkgoHelper()
	fresh := &corev1.Pod{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: pod.Name, Namespace: pod.Namespace}, fresh)).To(Succeed())
	fresh.Status.Phase = corev1.PodRunning
	fresh.Status.PodIP = "10.0.0.10"
	fresh.Status.Conditions = []corev1.PodCondition{{
		Type:   corev1.PodReady,
		Status: corev1.ConditionTrue,
	}}
	Expect(k8sClient.Status().Update(ctx, fresh)).To(Succeed())
}

func createAdminSecrets(ctx context.Context, namespace string) {
	GinkgoHelper()
	createAdminSecretsFor(ctx, namespace, "oc")
}

func createAdminSecretsFor(ctx context.Context, namespace, instance string) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: kubeconfigSecretName(instance), Namespace: namespace},
		Data:       map[string][]byte{kubeconfigDataKey: []byte(tokenKubeconfig)},
	})).To(Succeed())
	createTLSSecretFor(ctx, namespace, instance)
	createProxyEndpoints(ctx, namespace, instance)
}

func createTLSSecret(ctx context.Context, namespace string) {
	GinkgoHelper()
	createTLSSecretFor(ctx, namespace, "oc")
}

func createTLSSecretFor(ctx context.Context, namespace, instance string) {
	GinkgoHelper()
	Expect(k8sClient.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: tlsSecretName(instance), Namespace: namespace},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			tlsCertKey: []byte("cert"),
			tlsKeyKey:  []byte("key"),
		},
	})).To(Succeed())
}

func krpVolumeConfigMapName(deploy *appsv1.Deployment) string {
	GinkgoHelper()
	for i := range deploy.Spec.Template.Spec.Volumes {
		vol := &deploy.Spec.Template.Spec.Volumes[i]
		if vol.Name == krpVolumeName && vol.ConfigMap != nil {
			return vol.ConfigMap.Name
		}
	}
	Fail("kube-rbac-proxy ConfigMap volume not found")
	return ""
}

func krpResourceAttributesFromCM(cm *corev1.ConfigMap) krpResourceAttributes {
	GinkgoHelper()
	var parsed krpConfig
	Expect(yaml.Unmarshal([]byte(cm.Data[krpConfigKey]), &parsed)).To(Succeed())
	return parsed.Authorization.ResourceAttributes
}

func clientMCPAccess(ctx context.Context, authz kubernetes.Interface, namespace, saInstance string, ra krpResourceAttributes, verb, name, subresource string) authorizationv1.SubjectAccessReviewStatus {
	GinkgoHelper()
	sar, err := authz.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: "system:serviceaccount:" + namespace + ":" + clientSAName(saInstance),
			Groups: []string{
				"system:serviceaccounts",
				"system:serviceaccounts:" + namespace,
				"system:authenticated",
			},
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace:   ra.Namespace,
				Verb:        verb,
				Group:       ra.APIGroup,
				Version:     ra.APIVersion,
				Resource:    ra.Resource,
				Subresource: subresource,
				Name:        name,
			},
		},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	return sar.Status
}

func markInstanceDeploymentsAvailable(ctx context.Context, namespace string) {
	GinkgoHelper()
	markDeploymentAvailable(ctx, namespace, childName("oc"))
	markDeploymentAvailable(ctx, namespace, proxyName("oc"))
}

func createProxyEndpoints(ctx context.Context, namespace, instance string) {
	GinkgoHelper()
	ready := true
	ep := proxyEndpointSlice(namespace, proxyName(instance), proxyName(instance), "10.0.0.8", &ready)
	err := k8sClient.Create(ctx, ep)
	if apierrors.IsAlreadyExists(err) {
		return
	}
	Expect(err).NotTo(HaveOccurred())
}

func markDeploymentAvailable(ctx context.Context, namespace, name string) {
	GinkgoHelper()
	deploy := &appsv1.Deployment{}
	Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, deploy)).To(Succeed())
	desired := int32(1)
	if deploy.Spec.Replicas != nil {
		desired = *deploy.Spec.Replicas
	}
	deploy.Status.ObservedGeneration = deploy.Generation
	deploy.Status.Replicas = desired
	deploy.Status.ReadyReplicas = desired
	deploy.Status.AvailableReplicas = desired
	deploy.Status.Conditions = []appsv1.DeploymentCondition{{
		Type:               appsv1.DeploymentAvailable,
		Status:             corev1.ConditionTrue,
		LastUpdateTime:     metav1.Now(),
		LastTransitionTime: metav1.Now(),
		Reason:             "MinimumReplicasAvailable",
		Message:            "test",
	}}
	Expect(k8sClient.Status().Update(ctx, deploy)).To(Succeed())
}

func sandboxPodObject(namespace, name, sessionID string, created, activity time.Time) *corev1.Pod {
	labels := sandboxLabels("oc")
	if sessionID != "" {
		labels[session.LabelSessionID] = sessionID
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    labels,
			Annotations: map[string]string{
				session.AnnotationCreatedAt:    created.UTC().Format(time.RFC3339),
				session.AnnotationLastActivity: activity.UTC().Format(time.RFC3339),
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "sandbox", Image: "pause"}}},
	}
}

func sessionSecret(namespace, sessionID string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      session.AuthSecretName(sessionID),
			Namespace: namespace,
			Labels:    map[string]string{session.LabelInstance: "oc", session.LabelComponent: session.ComponentSandbox, session.LabelSessionID: sessionID},
		},
		Data: map[string][]byte{"token": []byte("x")},
	}
}
