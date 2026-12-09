package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/codeready-toolchain/cli-mcp-operator/pkg/agent"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testNamespace = "cli-mcp"
	testInstance  = "oc"
	testSA        = "cli-mcp-oc-sandbox"
	//nolint:gosec // G101: K8s Secret resource name, not a credential
	testKubeSecret = "cli-mcp-oc-kubeconfig"
)

func newTestConfig() SandboxConfig {
	cfg := DefaultConfig()
	cfg.HMACKey = "test-hmac-key"
	cfg.Image = "quay.io/codeready-toolchain/cli-mcp-sandbox:v0.1.0-test"
	cfg.Namespace = testNamespace
	cfg.InstanceName = testInstance
	cfg.ServiceAccountName = testSA
	cfg.KubeconfigSecret = testKubeSecret
	return cfg
}

func newTestManager(t *testing.T, objects ...corev1.Pod) *SessionManager {
	t.Helper()
	client := fake.NewSimpleClientset()
	ctx := context.Background()
	for i := range objects {
		_, err := client.CoreV1().Pods(testNamespace).Create(ctx, &objects[i], metav1.CreateOptions{})
		require.NoError(t, err)
	}
	return newTestManagerWithClient(t, client)
}

func newTestManagerWithClient(t *testing.T, client kubernetes.Interface) *SessionManager {
	t.Helper()
	mgr, err := NewSessionManager(client, newTestConfig(), slog.Default())
	require.NoError(t, err)
	return mgr
}

func readyPod(sessionID, ip string, createdAt time.Time) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              podNamePrefix + sessionID,
			Namespace:         testNamespace,
			CreationTimestamp: metav1.NewTime(createdAt),
			Labels: map[string]string{
				LabelSessionID: sessionID,
				LabelComponent: ComponentSandbox,
				LabelInstance:  testInstance,
			},
			Annotations: map[string]string{
				AnnotationCreatedAt:    createdAt.Format(time.RFC3339),
				AnnotationLastActivity: createdAt.Format(time.RFC3339),
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			PodIP: ip,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
			},
		},
	}
}

// agentPortFromURL extracts the numeric port from an httptest server URL.
func agentPortFromURL(t *testing.T, serverURL string) int {
	t.Helper()
	host := strings.TrimPrefix(serverURL, "http://")
	parts := strings.Split(host, ":")
	require.Len(t, parts, 2)
	port, err := strconv.Atoi(parts[1])
	require.NoError(t, err)
	return port
}

func TestValidateSessionID(t *testing.T) {
	tests := []struct {
		name    string
		id      string
		wantErr bool
	}{
		{"valid lowercase", "abc123", false},
		{"valid with hyphens", "inv-abc-123", false},
		{"single char", "a", false},
		{"max length 63", strings.Repeat("a", 63), false},
		{"too long 64 chars", strings.Repeat("a", 64), true},
		{"starts with hyphen", "-abc", true},
		{"ends with hyphen", "abc-", true},
		{"uppercase", "ABC", true},
		{"contains underscore", "abc_123", true},
		{"contains dot", "abc.123", true},
		{"empty string", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// when
			err := ValidateSessionID(tt.id)

			// then
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestComputeToken(t *testing.T) {
	t.Run("deterministic for same inputs", func(t *testing.T) {
		// when
		t1 := computeToken("key", "session-1")
		t2 := computeToken("key", "session-1")

		// then
		assert.Equal(t, t1, t2)
	})

	t.Run("different sessions produce different tokens", func(t *testing.T) {
		// when
		t1 := computeToken("key", "session-1")
		t2 := computeToken("key", "session-2")

		// then
		assert.NotEqual(t, t1, t2)
	})

	t.Run("different keys produce different tokens", func(t *testing.T) {
		// when
		t1 := computeToken("key-a", "session-1")
		t2 := computeToken("key-b", "session-1")

		// then
		assert.NotEqual(t, t1, t2)
	})

	t.Run("returns 64 hex chars", func(t *testing.T) {
		// when
		token := computeToken("key", "session-1")

		// then — SHA-256 = 32 bytes = 64 hex chars
		assert.Len(t, token, 64)
	})
}

func TestNewSessionManagerValidation(t *testing.T) {
	client := fake.NewSimpleClientset()

	t.Run("rejects empty HMACKey", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.HMACKey = ""

		_, err := NewSessionManager(client, cfg, slog.Default())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "HMACKey")
	})

	t.Run("rejects empty Image", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.Image = ""

		_, err := NewSessionManager(client, cfg, slog.Default())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "Image")
	})

	t.Run("rejects empty InstanceName", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.InstanceName = ""

		_, err := NewSessionManager(client, cfg, slog.Default())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "InstanceName")
	})

	t.Run("rejects empty Namespace", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.Namespace = ""

		_, err := NewSessionManager(client, cfg, slog.Default())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "Namespace")
	})

	t.Run("rejects empty ServiceAccountName", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.ServiceAccountName = ""

		_, err := NewSessionManager(client, cfg, slog.Default())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "ServiceAccountName")
	})

	t.Run("rejects empty KubeconfigSecret", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.KubeconfigSecret = ""

		_, err := NewSessionManager(client, cfg, slog.Default())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "KubeconfigSecret")
	})

	t.Run("proxy mode rejects KubeconfigSecret", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.ProxyService = "cli-mcp-oc-proxy"
		cfg.ProxyCASecret = "cli-mcp-oc-proxy-ca"

		_, err := NewSessionManager(client, cfg, slog.Default())

		require.Error(t, err)
		assert.Contains(t, err.Error(), "KubeconfigSecret")
	})

	t.Run("proxy mode does not require KubeconfigSecret", func(t *testing.T) {
		cfg := newTestConfig()
		cfg.KubeconfigSecret = ""
		cfg.ProxyService = "cli-mcp-oc-proxy"
		cfg.ProxyCASecret = "cli-mcp-oc-proxy-ca"

		mgr, err := NewSessionManager(client, cfg, slog.Default())

		require.NoError(t, err)
		assert.NotNil(t, mgr)
	})

	t.Run("accepts valid config", func(t *testing.T) {
		mgr, err := NewSessionManager(client, newTestConfig(), slog.Default())

		require.NoError(t, err)
		assert.NotNil(t, mgr)
	})
}

func TestGetOrCreatePod(t *testing.T) {
	t.Run("cache hit returns cached IP", func(t *testing.T) {
		// given
		mgr := newTestManager(t)
		mgr.cache.Set("inv-1", "10.0.0.1", "pod-inv-1")

		// when
		ip, err := mgr.GetOrCreatePod(context.Background(), "inv-1")

		// then
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.1", ip)
	})

	t.Run("discovers existing ready pod", func(t *testing.T) {
		// given
		pod := readyPod("inv-2", "10.0.0.2", time.Now().Add(-5*time.Minute))
		mgr := newTestManager(t, pod)

		// when
		ip, err := mgr.GetOrCreatePod(context.Background(), "inv-2")

		// then
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.2", ip)

		cachedIP, cachedName, ok := mgr.cache.Get("inv-2")
		assert.True(t, ok)
		assert.Equal(t, "10.0.0.2", cachedIP)
		assert.Equal(t, podNamePrefix+"inv-2", cachedName)
	})

	t.Run("waits for pending discovered pod to become ready", func(t *testing.T) {
		// given — labeled pod exists but is not Ready yet
		sessionID := "inv-pending"
		pod := readyPod(sessionID, "", time.Now())
		pod.Status.Phase = corev1.PodPending
		pod.Status.PodIP = ""
		pod.Status.Conditions = nil
		mgr := newTestManager(t, pod)
		ctx := context.Background()

		done := make(chan error, 1)
		go func() {
			time.Sleep(50 * time.Millisecond)
			done <- markPodReady(mgr, sessionID, "10.0.0.42")
		}()

		// when
		ip, err := mgr.GetOrCreatePod(ctx, sessionID)

		// then
		require.NoError(t, <-done)
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.42", ip)
		cachedIP, cachedName, ok := mgr.cache.Get(sessionID)
		assert.True(t, ok)
		assert.Equal(t, "10.0.0.42", cachedIP)
		assert.Equal(t, podNamePrefix+sessionID, cachedName)
	})

	t.Run("selects oldest ready pod", func(t *testing.T) {
		// given
		older := readyPod("inv-3", "10.0.0.10", time.Now().Add(-10*time.Minute))
		older.Name = podNamePrefix + "inv-3-old"
		newer := readyPod("inv-3", "10.0.0.20", time.Now().Add(-1*time.Minute))
		newer.Name = podNamePrefix + "inv-3-new"
		mgr := newTestManager(t, older, newer)

		// when
		ip, err := mgr.GetOrCreatePod(context.Background(), "inv-3")

		// then
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.10", ip)
	})

	t.Run("does not discover a pod from another instance", func(t *testing.T) {
		other := readyPod("inv-other", "10.0.0.9", time.Now())
		other.Name = "cli-mcp-sandbox-aws-inv-other"
		other.Labels[LabelInstance] = "aws"
		mgr := newTestManager(t, other)
		ctx := t.Context()
		done := make(chan error, 1)
		go func() { done <- markPodReady(mgr, "inv-other", "10.0.0.8") }()

		ip, err := mgr.GetOrCreatePod(ctx, "inv-other")

		require.NoError(t, <-done)
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.8", ip, "should create a new pod for this instance, not reuse the other instance's pod")
		pods, listErr := mgr.clientset.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{
			LabelSelector: AssignedSelector(testInstance, "inv-other"),
		})
		require.NoError(t, listErr)
		require.Len(t, pods.Items, 1)
		assert.Equal(t, testInstance, pods.Items[0].Labels[LabelInstance])
	})

	t.Run("rejects invalid session ID", func(t *testing.T) {
		// given
		mgr := newTestManager(t)

		// when
		_, err := mgr.GetOrCreatePod(context.Background(), "INVALID_ID")

		// then
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid session ID")
	})

	t.Run("creates pod on demand when cache empty", func(t *testing.T) {
		// given
		sessionID := "inv-ondemand"
		mgr := newTestManager(t)
		ctx := context.Background()
		done := make(chan error, 1)
		go func() { done <- markPodReady(mgr, sessionID, "10.0.0.99") }()

		// when
		ip, err := mgr.GetOrCreatePod(ctx, sessionID)

		// then
		require.NoError(t, <-done)
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.99", ip)
		cachedIP, _, ok := mgr.cache.Get(sessionID)
		assert.True(t, ok)
		assert.Equal(t, "10.0.0.99", cachedIP)
		_, secretErr := mgr.clientset.CoreV1().Secrets(testNamespace).Get(ctx, AuthSecretName(sessionID), metav1.GetOptions{})
		require.NoError(t, secretErr)
	})

	t.Run("rediscovers UUID pool pod after failed claim", func(t *testing.T) {
		sessionID := "inv-rediscover"
		poolPod := readyPod(sessionID, "10.0.0.55", time.Now().Add(-time.Minute))
		poolPod.Name = "cli-mcp-sandbox-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

		client := fake.NewSimpleClientset()
		lists := 0
		client.PrependReactor("list", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			lists++
			if lists < 3 {
				return true, &corev1.PodList{}, nil
			}
			return true, &corev1.PodList{Items: []corev1.Pod{*poolPod.DeepCopy()}}, nil
		})
		client.PrependReactor("create", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			t.Fatal("must not create on-demand pod after rediscover")
			return true, nil, fmt.Errorf("unexpected create")
		})
		mgr := newTestManagerWithClient(t, client)

		ip, err := mgr.GetOrCreatePod(t.Context(), sessionID)

		require.NoError(t, err)
		assert.Equal(t, "10.0.0.55", ip)
		assert.GreaterOrEqual(t, lists, 3)
		cachedIP, cachedName, ok := mgr.cache.Get(sessionID)
		assert.True(t, ok)
		assert.Equal(t, "10.0.0.55", cachedIP)
		assert.Equal(t, poolPod.Name, cachedName)
	})

	t.Run("rediscovers when create returns AlreadyExists", func(t *testing.T) {
		// given
		sessionID := "inv-exists"
		existing := readyPod(sessionID, "10.0.0.77", time.Now().Add(-2*time.Minute))
		client := fake.NewSimpleClientset()
		client.PrependReactor("create", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			require.NoError(t, client.Tracker().Add(existing.DeepCopy()))
			return true, nil, apierrors.NewAlreadyExists(schema.GroupResource{Resource: "pods"}, existing.Name)
		})
		mgr := newTestManagerWithClient(t, client)

		// when
		ip, err := mgr.GetOrCreatePod(context.Background(), sessionID)

		// then
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.77", ip)
		cachedIP, _, ok := mgr.cache.Get(sessionID)
		assert.True(t, ok)
		assert.Equal(t, "10.0.0.77", cachedIP)
	})
}

// markPodReady updates a newly created sandbox pod to Running/Ready so waitForReady can succeed.
func markPodReady(mgr *SessionManager, sessionID, ip string) error {
	ctx := context.Background()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pod, err := mgr.clientset.CoreV1().Pods(testNamespace).Get(ctx, podNamePrefix+sessionID, metav1.GetOptions{})
		if err != nil {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		pod.Status.Phase = corev1.PodRunning
		pod.Status.PodIP = ip
		pod.Status.Conditions = []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionTrue},
		}
		_, err = mgr.clientset.CoreV1().Pods(testNamespace).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
		return err
	}
	return fmt.Errorf("pod %s not found before deadline", podNamePrefix+sessionID)
}

func TestWaitAndCacheClaim(t *testing.T) {
	t.Run("rediscovers sibling and does not delete the auth Secret", func(t *testing.T) {
		sessionID := "sess-wait-dedupe"
		sibling := readyPod(sessionID, "10.0.0.21", time.Now().Add(-time.Minute))
		sibling.Name = "cli-mcp-sandbox-older-uuid"
		client := fake.NewSimpleClientset(sibling.DeepCopy())
		_, err := client.CoreV1().Secrets(testNamespace).Create(t.Context(), buildAuthSecret(testNamespace, testInstance, sessionID, "tok"), metav1.CreateOptions{})
		require.NoError(t, err)
		mgr := newTestManagerWithClient(t, client)

		ip, waitErr := mgr.waitAndCacheClaim(t.Context(), sessionID, "missing-claimed", "10.0.0.99")

		require.NoError(t, waitErr)
		assert.Equal(t, "10.0.0.21", ip)
		cachedIP, cachedName, ok := mgr.cache.Get(sessionID)
		assert.True(t, ok)
		assert.Equal(t, "10.0.0.21", cachedIP)
		assert.Equal(t, sibling.Name, cachedName)
		_, secretErr := client.CoreV1().Secrets(testNamespace).Get(t.Context(), AuthSecretName(sessionID), metav1.GetOptions{})
		require.NoError(t, secretErr)
	})

	t.Run("excludes the claimed pod and does not wait for a pending sibling", func(t *testing.T) {
		sessionID := "sess-wait-exclude"
		claimedName := "claimed-pending"
		claimed := readyPod(sessionID, "", time.Now())
		claimed.Name = claimedName
		claimed.Status.Phase = corev1.PodPending
		claimed.Status.PodIP = ""
		claimed.Status.Conditions = nil

		sibling := readyPod(sessionID, "", time.Now().Add(-time.Minute))
		sibling.Name = "cli-mcp-sandbox-older-uuid"
		sibling.Status.Phase = corev1.PodPending
		sibling.Status.PodIP = ""
		sibling.Status.Conditions = nil

		client := fake.NewSimpleClientset(claimed.DeepCopy(), sibling.DeepCopy())
		client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
			get, ok := action.(k8stesting.GetAction)
			if !ok {
				return false, nil, nil
			}
			if get.GetName() != claimedName {
				return true, nil, fmt.Errorf("must not waitForReady on %s", get.GetName())
			}
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "pods"}, claimedName)
		})
		_, err := client.CoreV1().Secrets(testNamespace).Create(t.Context(), buildAuthSecret(testNamespace, testInstance, sessionID, "tok"), metav1.CreateOptions{})
		require.NoError(t, err)
		mgr := newTestManagerWithClient(t, client)

		start := time.Now()
		_, waitErr := mgr.waitAndCacheClaim(t.Context(), sessionID, claimedName, "10.0.0.99")

		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "claimed pod not ready")
		assert.Less(t, time.Since(start), time.Second, "must not waitForReady on the claimed or sibling pod")
		_, secretErr := client.CoreV1().Secrets(testNamespace).Get(t.Context(), AuthSecretName(sessionID), metav1.GetOptions{})
		require.NoError(t, secretErr, "pending sibling must keep the auth Secret")
	})

	t.Run("does not delete the auth Secret when sibling list fails", func(t *testing.T) {
		sessionID := "sess-wait-list-err"
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "pods", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, fmt.Errorf("list assigned pods failed")
		})
		_, err := client.CoreV1().Secrets(testNamespace).Create(t.Context(), buildAuthSecret(testNamespace, testInstance, sessionID, "tok"), metav1.CreateOptions{})
		require.NoError(t, err)
		mgr := newTestManagerWithClient(t, client)

		_, waitErr := mgr.waitAndCacheClaim(t.Context(), sessionID, "missing-claimed", "10.0.0.99")

		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "list assigned pods")
		_, secretErr := client.CoreV1().Secrets(testNamespace).Get(t.Context(), AuthSecretName(sessionID), metav1.GetOptions{})
		require.NoError(t, secretErr, "list error must not delete the auth Secret")
	})

	t.Run("cleans up the claimed pod when wait fails and no sibling exists", func(t *testing.T) {
		sessionID := "sess-wait-cleanup"
		client := fake.NewSimpleClientset()
		_, err := client.CoreV1().Secrets(testNamespace).Create(t.Context(), buildAuthSecret(testNamespace, testInstance, sessionID, "tok"), metav1.CreateOptions{})
		require.NoError(t, err)
		mgr := newTestManagerWithClient(t, client)

		_, waitErr := mgr.waitAndCacheClaim(t.Context(), sessionID, "missing-claimed", "10.0.0.99")

		require.Error(t, waitErr)
		assert.Contains(t, waitErr.Error(), "claimed pod not ready")
		_, _, ok := mgr.cache.Get(sessionID)
		assert.False(t, ok)
		_, secretErr := client.CoreV1().Secrets(testNamespace).Get(t.Context(), AuthSecretName(sessionID), metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(secretErr), "auth Secret must be deleted when no sibling kept the session")
	})
}

func TestBuildPodSpec(t *testing.T) {
	// given
	mgr := newTestManager(t)

	// when
	pod, err := mgr.buildPodSpec("inv-spec")
	require.NoError(t, err)

	// then — name and namespace
	assert.Equal(t, podNamePrefix+"inv-spec", pod.Name)
	assert.Equal(t, testNamespace, pod.Namespace)

	// then — labels
	assert.Equal(t, "inv-spec", pod.Labels[LabelSessionID])
	assert.Equal(t, ComponentSandbox, pod.Labels[LabelComponent])
	assert.Equal(t, testInstance, pod.Labels[LabelInstance])

	// then — annotations
	assert.NotEmpty(t, pod.Annotations[AnnotationCreatedAt])
	assert.NotEmpty(t, pod.Annotations[AnnotationLastActivity])

	// then — pod security context (no hardcoded UID/GID; OpenShift assigns from namespace range)
	require.NotNil(t, pod.Spec.SecurityContext)
	assert.True(t, *pod.Spec.SecurityContext.RunAsNonRoot)
	assert.Nil(t, pod.Spec.SecurityContext.RunAsUser)
	assert.Nil(t, pod.Spec.SecurityContext.RunAsGroup)

	// then — container security
	require.Len(t, pod.Spec.Containers, 1)
	container := pod.Spec.Containers[0]
	assert.False(t, *container.SecurityContext.AllowPrivilegeEscalation)
	assert.Contains(t, container.SecurityContext.Capabilities.Drop, corev1.Capability("ALL"))

	// then — readiness probe (exec curl /health on loopback; works with server-only NetworkPolicy)
	require.NotNil(t, container.ReadinessProbe)
	require.NotNil(t, container.ReadinessProbe.Exec)
	require.Equal(t, []string{
		"curl",
		"-fsS",
		"--max-time",
		"1",
		"http://127.0.0.1:8090/health",
	}, container.ReadinessProbe.Exec.Command)
	assert.Nil(t, container.ReadinessProbe.HTTPGet)
	assert.Equal(t, int32(2), container.ReadinessProbe.InitialDelaySeconds)
	assert.Equal(t, int32(2), container.ReadinessProbe.TimeoutSeconds)
	assert.Equal(t, int32(10), container.ReadinessProbe.PeriodSeconds)

	// then — volumes and mounts
	assert.Len(t, pod.Spec.Volumes, 2)
	assert.Len(t, container.VolumeMounts, 2)

	// then — env vars
	envNames := make(map[string]bool)
	for _, e := range container.Env {
		envNames[e.Name] = true
	}
	assert.True(t, envNames["KUBECONFIG"])
	assert.True(t, envNames["HOME"])
	assert.True(t, envNames["SANDBOX_AUTH_TOKEN"])

	require.NotNil(t, pod.Spec.AutomountServiceAccountToken)
	assert.False(t, *pod.Spec.AutomountServiceAccountToken)
	assert.Equal(t, testSA, pod.Spec.ServiceAccountName)
	require.Len(t, pod.Spec.Volumes, 2)
	assert.Equal(t, testKubeSecret, pod.Spec.Volumes[0].Secret.SecretName)
}

func TestBuildAuthSecret(t *testing.T) {
	// given
	mgr := newTestManager(t)
	token := computeToken(mgr.config.HMACKey, "inv-sec")

	// when
	secret := buildAuthSecret(testNamespace, testInstance, "inv-sec", token)

	// then
	assert.Equal(t, AuthSecretName("inv-sec"), secret.Name)
	assert.Equal(t, testNamespace, secret.Namespace)
	assert.Equal(t, "inv-sec", secret.Labels[LabelSessionID])
	assert.Equal(t, ComponentSandbox, secret.Labels[LabelComponent])
	assert.Equal(t, testInstance, secret.Labels[LabelInstance])
	assert.Equal(t, token, secret.StringData["token"])
}

func TestShouldCleanupAfterWaitFailure(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"deadline exceeded", context.DeadlineExceeded, false},
		{"wrapped canceled", fmt.Errorf("wait: %w", context.Canceled), false},
		{"wrapped deadline", fmt.Errorf("wait: %w", context.DeadlineExceeded), false},
		{"ready timeout", fmt.Errorf("pod %q not ready within %s", "p", readyTimeout), true},
		{"other error", errors.New("get pod failed"), true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, shouldCleanupAfterWaitFailure(tt.err))
		})
	}
}

func TestIsPodReady(t *testing.T) {
	tests := []struct {
		name  string
		pod   corev1.Pod
		ready bool
	}{
		{
			"running with PodReady true",
			corev1.Pod{Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			}},
			true,
		},
		{
			"running with PodReady false",
			corev1.Pod{Status: corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
			}},
			false,
		},
		{
			"pending phase",
			corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}},
			false,
		},
		{
			"running without conditions",
			corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}},
			false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// when
			result := isPodReady(&tt.pod)

			// then
			assert.Equal(t, tt.ready, result)
		})
	}
}

func TestCleanupSession(t *testing.T) {
	// given
	pod := readyPod("inv-clean", "10.0.0.5", time.Now())
	mgr := newTestManager(t, pod)
	mgr.cache.Set("inv-clean", "10.0.0.5", podNamePrefix+"inv-clean")

	ctx := context.Background()
	secret := buildAuthSecret(testNamespace, testInstance, "inv-clean", "tok")
	_, err := mgr.clientset.CoreV1().Secrets(testNamespace).Create(ctx, secret, metav1.CreateOptions{})
	require.NoError(t, err)

	// when
	err = mgr.CleanupSession(ctx, "inv-clean")

	// then
	require.NoError(t, err)

	_, _, ok := mgr.cache.Get("inv-clean")
	assert.False(t, ok, "cache entry should be cleared")

	pods, err := mgr.clientset.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: AssignedSelector(testInstance, "inv-clean"),
	})
	require.NoError(t, err)
	assert.Empty(t, pods.Items, "pods should be deleted")

	_, err = mgr.clientset.CoreV1().Secrets(testNamespace).Get(ctx, AuthSecretName("inv-clean"), metav1.GetOptions{})
	assert.Error(t, err, "secret should be deleted")
}

func TestExecuteCommand(t *testing.T) {
	t.Run("proxies command and returns response", func(t *testing.T) {
		// given
		expectedResp := agent.ExecResponse{
			Stdout:     "hello world",
			Stderr:     "",
			ExitCode:   0,
			DurationMs: 42,
		}

		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/exec", r.URL.Path)
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "))

			var req agent.ExecRequest
			if decodeErr := json.NewDecoder(r.Body).Decode(&req); decodeErr != nil {
				t.Errorf("decode request: %v", decodeErr)
				return
			}
			assert.Equal(t, "echo hello", req.Command)
			assert.Equal(t, 60, req.Timeout)

			w.Header().Set("Content-Type", "application/json")
			if encodeErr := json.NewEncoder(w).Encode(expectedResp); encodeErr != nil {
				t.Errorf("encode response: %v", encodeErr)
			}
		}))
		t.Cleanup(ts.Close)

		mgr := newTestManager(t)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.cache.Set("inv-exec", "127.0.0.1", "pod-exec")

		// when
		resp, err := mgr.ExecuteCommand(context.Background(), "inv-exec", "echo hello", 60)

		// then
		require.NoError(t, err)
		assert.Equal(t, "hello world", resp.Stdout)
		assert.Equal(t, 0, resp.ExitCode)
		assert.Equal(t, int64(42), resp.DurationMs)
	})

	t.Run("sends correct HMAC token", func(t *testing.T) {
		// given
		cfg := newTestConfig()
		expectedToken := computeToken(cfg.HMACKey, "inv-token")

		var receivedToken string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			receivedToken = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			w.Header().Set("Content-Type", "application/json")
			if encodeErr := json.NewEncoder(w).Encode(agent.ExecResponse{}); encodeErr != nil {
				t.Errorf("encode response: %v", encodeErr)
			}
		}))
		t.Cleanup(ts.Close)

		mgr := newTestManager(t)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.cache.Set("inv-token", "127.0.0.1", "pod-token")

		// when
		_, err := mgr.ExecuteCommand(context.Background(), "inv-token", "ls", 30)

		// then
		require.NoError(t, err)
		assert.Equal(t, expectedToken, receivedToken)
	})

	t.Run("transport failure keeps the cache while the pod exists", func(t *testing.T) {
		// given — cache points at localhost; AgentPort has nothing listening
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		closedPort := ln.Addr().(*net.TCPAddr).Port
		require.NoError(t, ln.Close())

		pod := readyPod("inv-transport", "127.0.0.1", time.Now().UTC())
		mgr := newTestManager(t, pod)
		mgr.config.AgentPort = closedPort
		mgr.SetHTTPClient(&http.Client{Timeout: 200 * time.Millisecond})
		mgr.cache.Set("inv-transport", "127.0.0.1", pod.Name)

		// when
		_, execErr := mgr.ExecuteCommand(context.Background(), "inv-transport", "echo hi", 5)

		// then
		require.Error(t, execErr)
		_, cachedName, ok := mgr.cache.Get("inv-transport")
		assert.True(t, ok, "cache stays while the sandbox pod still exists")
		assert.Equal(t, pod.Name, cachedName)
		pods, listErr := mgr.clientset.CoreV1().Pods(testNamespace).List(context.Background(), metav1.ListOptions{})
		require.NoError(t, listErr)
		assert.Len(t, pods.Items, 1)
	})

	t.Run("updates last-activity even if cache expires during Execute", func(t *testing.T) {
		// given — expire the cache while the agent request is in flight
		createdAt := time.Now().UTC().Add(-time.Minute)
		pod := readyPod("inv-activity", "127.0.0.1", createdAt)
		oldActivity := createdAt.Format(time.RFC3339)

		started := make(chan struct{})
		release := make(chan struct{})
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			w.Header().Set("Content-Type", "application/json")
			if encodeErr := json.NewEncoder(w).Encode(agent.ExecResponse{Stdout: "ok", ExitCode: 0}); encodeErr != nil {
				t.Errorf("encode response: %v", encodeErr)
			}
		}))
		t.Cleanup(ts.Close)

		mgr := newTestManager(t, pod)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.cache.Set("inv-activity", "127.0.0.1", pod.Name)

		errCh := make(chan error, 1)
		go func() {
			_, err := mgr.ExecuteCommand(context.Background(), "inv-activity", "sleep 1", 60)
			errCh <- err
		}()

		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("agent request did not start")
		}
		mgr.cache.Delete("inv-activity")
		close(release)

		// when / then
		require.NoError(t, <-errCh)
		require.Eventually(t, func() bool {
			updated, getErr := mgr.clientset.CoreV1().Pods(testNamespace).Get(
				context.Background(), pod.Name, metav1.GetOptions{},
			)
			if getErr != nil {
				return false
			}
			return updated.Annotations[AnnotationLastActivity] != oldActivity
		}, time.Second, 10*time.Millisecond, "last-activity should be patched using pre-Execute podName")
	})
}

func proxySandboxConfig() SandboxConfig {
	cfg := newTestConfig()
	cfg.KubeconfigSecret = ""
	cfg.ProxyService = "cli-mcp-oc-proxy"
	cfg.ProxyClusterIP = "10.96.0.15"
	cfg.ProxyCASecret = "cli-mcp-oc-proxy-ca"
	return cfg
}

func seedProxyGate(t *testing.T, client kubernetes.Interface, ready bool) {
	t.Helper()
	_, err := client.DiscoveryV1().EndpointSlices(testNamespace).Create(t.Context(), proxySlice(testNamespace, "cli-mcp-oc-proxy", "cli-mcp-oc-proxy", ready), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = client.NetworkingV1().NetworkPolicies(testNamespace).Create(t.Context(), &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: SandboxNetworkPolicyName(testInstance), Namespace: testNamespace},
		Spec: networkingv1.NetworkPolicySpec{
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
}

func openProxyGate(t *testing.T, client kubernetes.Interface) {
	t.Helper()
	np, err := client.NetworkingV1().NetworkPolicies(testNamespace).Get(t.Context(), SandboxNetworkPolicyName(testInstance), metav1.GetOptions{})
	require.NoError(t, err)
	np.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}
	_, err = client.NetworkingV1().NetworkPolicies(testNamespace).Update(t.Context(), np, metav1.UpdateOptions{})
	require.NoError(t, err)
	ep, err := client.DiscoveryV1().EndpointSlices(testNamespace).Get(t.Context(), "cli-mcp-oc-proxy", metav1.GetOptions{})
	require.NoError(t, err)
	ready := true
	ep.Endpoints[0].Conditions.Ready = &ready
	_, err = client.DiscoveryV1().EndpointSlices(testNamespace).Update(t.Context(), ep, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func proxySlice(namespace, name, service string, ready bool) *discoveryv1.EndpointSlice {
	readyVal := ready
	return &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{discoveryv1.LabelServiceName: service},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{"10.9.9.9"},
			Conditions: discoveryv1.EndpointConditions{Ready: &readyVal},
		}},
	}
}

func TestProxyGate(t *testing.T) {
	t.Run("blocks claim until endpoints and egress are ready", func(t *testing.T) {
		pool := readyPod("ignored", "10.0.0.4", time.Now())
		pool.Name = "pool-1"
		delete(pool.Labels, LabelSessionID)
		client := fake.NewSimpleClientset(&pool)
		seedProxyGate(t, client, false)
		mgr, err := NewSessionManager(client, proxySandboxConfig(), slog.Default())
		require.NoError(t, err)

		_, err = mgr.GetOrCreatePod(t.Context(), "inv-claim")
		require.Error(t, err)
		got, err := client.CoreV1().Pods(testNamespace).Get(t.Context(), "pool-1", metav1.GetOptions{})
		require.NoError(t, err)
		assert.Empty(t, got.Labels[LabelSessionID])
	})

	t.Run("blocks create until endpoints and egress are ready", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		seedProxyGate(t, client, false)
		mgr, err := NewSessionManager(client, proxySandboxConfig(), slog.Default())
		require.NoError(t, err)

		_, err = mgr.GetOrCreatePod(t.Context(), "inv-create")
		require.Error(t, err)
		pods, listErr := client.CoreV1().Pods(testNamespace).List(t.Context(), metav1.ListOptions{})
		require.NoError(t, listErr)
		assert.Empty(t, pods.Items)

		openProxyGate(t, client)
		_, err = mgr.GetOrCreatePod(t.Context(), "inv-create")
		require.Error(t, err)
		pods, listErr = client.CoreV1().Pods(testNamespace).List(t.Context(), metav1.ListOptions{})
		require.NoError(t, listErr)
		assert.Empty(t, pods.Items)

		mgr.proxyGateTTL = 0
		done := make(chan error, 1)
		go func() { done <- markPodReady(mgr, "inv-create", "10.0.0.99") }()
		ip, err := mgr.GetOrCreatePod(t.Context(), "inv-create")
		require.NoError(t, <-done)
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.99", ip)
	})

	t.Run("does not block an already assigned pod", func(t *testing.T) {
		pod := readyPod("inv-kept", "10.0.0.3", time.Now())
		client := fake.NewSimpleClientset(&pod)
		mgr, err := NewSessionManager(client, proxySandboxConfig(), slog.Default())
		require.NoError(t, err)

		ip, err := mgr.GetOrCreatePod(t.Context(), "inv-kept")
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.3", ip)
	})
}

func TestEnsureProxyReadyDoesNotCacheContextErrors(t *testing.T) {
	t.Parallel()
	for _, lookupErr := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(lookupErr.Error(), func(t *testing.T) {
			t.Parallel()
			client := fake.NewSimpleClientset()
			seedProxyGate(t, client, true)
			openProxyGate(t, client)
			var once sync.Once
			client.PrependReactor("list", "endpointslices", func(k8stesting.Action) (bool, runtime.Object, error) {
				fail := false
				once.Do(func() { fail = true })
				if fail {
					return true, nil, lookupErr
				}
				return false, nil, nil
			})
			mgr, err := NewSessionManager(client, proxySandboxConfig(), slog.Default())
			require.NoError(t, err)

			err = mgr.ensureProxyReady(t.Context())
			require.ErrorIs(t, err, lookupErr)
			require.NoError(t, mgr.ensureProxyReady(t.Context()))
		})
	}
}

func TestEnsureProxyReadyDoesNotHoldLockDuringLookup(t *testing.T) {
	client := fake.NewSimpleClientset()
	seedProxyGate(t, client, true)
	openProxyGate(t, client)

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var gets atomic.Int32
	client.PrependReactor("list", "endpointslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		gets.Add(1)
		once.Do(func() { close(started) })
		<-release
		return false, nil, nil
	})
	mgr, err := NewSessionManager(client, proxySandboxConfig(), slog.Default())
	require.NoError(t, err)

	leaderErr := make(chan error, 1)
	go func() { leaderErr <- mgr.ensureProxyReady(context.Background()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("lookup did not start")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	followerErr := make(chan error, 1)
	go func() { followerErr <- mgr.ensureProxyReady(canceled) }()
	select {
	case err := <-followerErr:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("canceled caller blocked behind in-flight lookup")
	}

	close(release)
	require.NoError(t, <-leaderErr)
	require.NoError(t, mgr.ensureProxyReady(context.Background()))
	assert.Equal(t, int32(1), gets.Load())
}

func TestEndpointSlicesReady(t *testing.T) {
	t.Parallel()
	ready := true
	notReady := false
	slice := func(ip string, ready *bool) discoveryv1.EndpointSlice {
		ep := discoveryv1.Endpoint{Conditions: discoveryv1.EndpointConditions{Ready: ready}}
		if ip != "" {
			ep.Addresses = []string{ip}
		}
		return discoveryv1.EndpointSlice{Endpoints: []discoveryv1.Endpoint{ep}}
	}
	assert.False(t, EndpointSlicesReady(nil))
	assert.False(t, EndpointSlicesReady([]discoveryv1.EndpointSlice{slice("10.0.0.1", &notReady)}))
	assert.False(t, EndpointSlicesReady([]discoveryv1.EndpointSlice{slice("", &ready)}))
	assert.True(t, EndpointSlicesReady([]discoveryv1.EndpointSlice{slice("10.0.0.1", nil)}))
	assert.True(t, EndpointSlicesReady([]discoveryv1.EndpointSlice{
		slice("10.0.0.1", &notReady),
		slice("10.0.0.2", &ready),
	}))
}

func TestLookupProxyReadyIgnoresOtherServices(t *testing.T) {
	client := fake.NewSimpleClientset()
	seedProxyGate(t, client, false)
	_, err := client.DiscoveryV1().EndpointSlices(testNamespace).Create(
		t.Context(), proxySlice(testNamespace, "other-svc", "other-svc", true), metav1.CreateOptions{},
	)
	require.NoError(t, err)
	np, err := client.NetworkingV1().NetworkPolicies(testNamespace).Get(t.Context(), SandboxNetworkPolicyName(testInstance), metav1.GetOptions{})
	require.NoError(t, err)
	np.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}
	_, err = client.NetworkingV1().NetworkPolicies(testNamespace).Update(t.Context(), np, metav1.UpdateOptions{})
	require.NoError(t, err)

	mgr, err := NewSessionManager(client, proxySandboxConfig(), slog.Default())
	require.NoError(t, err)
	err = mgr.ensureProxyReady(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no ready endpoint addresses")
}

func TestExecuteCommandWaitsForAssignment(t *testing.T) {
	t.Run("retries until the agent is assigned", func(t *testing.T) {
		var calls atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"agent not assigned"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if encodeErr := json.NewEncoder(w).Encode(agent.ExecResponse{Stdout: "ok", ExitCode: 0}); encodeErr != nil {
				t.Errorf("encode response: %v", encodeErr)
			}
		}))
		t.Cleanup(ts.Close)

		mgr := newTestManager(t)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.assignPoll = 10 * time.Millisecond
		mgr.cache.Set("inv-wait", "127.0.0.1", "pod-wait")

		resp, err := mgr.ExecuteCommand(context.Background(), "inv-wait", "echo ok", 30)
		require.NoError(t, err)
		assert.Equal(t, "ok", resp.Stdout)
		assert.GreaterOrEqual(t, calls.Load(), int32(2))
	})

	t.Run("returns the 503 when the agent stays unassigned", func(t *testing.T) {
		var calls atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"agent not assigned"}`))
		}))
		t.Cleanup(ts.Close)

		mgr := newTestManager(t)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.assignWait = 200 * time.Millisecond
		mgr.assignPoll = 40 * time.Millisecond
		mgr.cache.Set("inv-stay", "127.0.0.1", "pod-stay")

		start := time.Now()
		_, err := mgr.ExecuteCommand(context.Background(), "inv-stay", "echo ok", 30)
		require.Error(t, err)
		var statusErr *agent.StatusError
		require.ErrorAs(t, err, &statusErr)
		assert.Equal(t, http.StatusServiceUnavailable, statusErr.StatusCode)
		assert.Contains(t, statusErr.Body, "agent not assigned")
		assert.GreaterOrEqual(t, calls.Load(), int32(2))
		assert.Less(t, time.Since(start), time.Second)
		_, _, ok := mgr.cache.Get("inv-stay")
		assert.True(t, ok, "a 503 is not a transport failure")
	})

	t.Run("does not retry a different 503", func(t *testing.T) {
		var calls atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"something else"}`))
		}))
		t.Cleanup(ts.Close)

		mgr := newTestManager(t)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.assignWait = 2 * time.Second
		mgr.cache.Set("inv-other", "127.0.0.1", "pod-other")

		_, err := mgr.ExecuteCommand(context.Background(), "inv-other", "echo ok", 30)
		require.Error(t, err)
		assert.Equal(t, int32(1), calls.Load())
	})

	t.Run("reassigns a restarted agent and retries exec", func(t *testing.T) {
		var assigned atomic.Bool
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/assign" {
				var got agent.AssignRequest
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if got.Token != computeToken("test-hmac-key", "inv-restart") {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assigned.Store(true)
				w.WriteHeader(http.StatusOK)
				return
			}
			if !assigned.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"agent not assigned"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if encodeErr := json.NewEncoder(w).Encode(agent.ExecResponse{Stdout: "ok", Stderr: "warn\n", ExitCode: 0}); encodeErr != nil {
				t.Errorf("encode response: %v", encodeErr)
			}
		}))
		t.Cleanup(ts.Close)

		mgr := newTestManager(t)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.assignWait = 30 * time.Millisecond
		mgr.assignPoll = 5 * time.Millisecond
		mgr.cache.Set("inv-restart", "127.0.0.1", "pod-restart")

		resp, err := mgr.ExecuteCommand(context.Background(), "inv-restart", "echo ok", 30)
		require.NoError(t, err)
		assert.Equal(t, "ok", resp.Stdout)
		assert.Equal(t, sessionResetNotice+"warn\n", resp.Stderr)
		assert.True(t, assigned.Load())
	})

	t.Run("does not recover again when the retry exec fails", func(t *testing.T) {
		var assigned atomic.Bool
		var assignCalls atomic.Int32
		var execAfterAssign atomic.Int32
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/assign" {
				assignCalls.Add(1)
				assigned.Store(true)
				w.WriteHeader(http.StatusOK)
				return
			}
			if !assigned.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"agent not assigned"}`))
				return
			}
			if execAfterAssign.Add(1) == 1 {
				hj, ok := w.(http.Hijacker)
				if !ok {
					http.Error(w, "no hijack", http.StatusInternalServerError)
					return
				}
				conn, _, err := hj.Hijack()
				if err != nil {
					return
				}
				_ = conn.Close()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if encodeErr := json.NewEncoder(w).Encode(agent.ExecResponse{Stdout: "unexpected", ExitCode: 0}); encodeErr != nil {
				t.Errorf("encode response: %v", encodeErr)
			}
		}))
		t.Cleanup(ts.Close)

		pod := readyPod("inv-netretry", "127.0.0.1", time.Now().UTC())
		mgr := newTestManager(t, pod)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.assignWait = 30 * time.Millisecond
		mgr.assignPoll = 5 * time.Millisecond
		mgr.cache.Set("inv-netretry", "127.0.0.1", pod.Name)

		_, err := mgr.ExecuteCommand(context.Background(), "inv-netretry", "echo ok", 30)
		require.Error(t, err)
		assert.Equal(t, int32(1), assignCalls.Load())
		assert.Equal(t, int32(1), execAfterAssign.Load())
		_, cachedName, ok := mgr.cache.Get("inv-netretry")
		assert.True(t, ok)
		assert.Equal(t, pod.Name, cachedName)
	})

	t.Run("does not mark a reset when assign returns already assigned", func(t *testing.T) {
		var assigned atomic.Bool
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/assign" {
				assigned.Store(true)
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"already assigned"}`))
				return
			}
			if !assigned.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":"agent not assigned"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if encodeErr := json.NewEncoder(w).Encode(agent.ExecResponse{Stdout: "ok", Stderr: "warn\n", ExitCode: 0}); encodeErr != nil {
				t.Errorf("encode response: %v", encodeErr)
			}
		}))
		t.Cleanup(ts.Close)

		mgr := newTestManager(t)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.assignWait = 30 * time.Millisecond
		mgr.assignPoll = 5 * time.Millisecond
		mgr.cache.Set("inv-assigned", "127.0.0.1", "pod-assigned")

		resp, err := mgr.ExecuteCommand(context.Background(), "inv-assigned", "echo ok", 30)
		require.NoError(t, err)
		assert.Equal(t, "ok", resp.Stdout)
		assert.Equal(t, "warn\n", resp.Stderr)
	})

	t.Run("drops the cache when the sandbox pod is gone", func(t *testing.T) {
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		closedPort := ln.Addr().(*net.TCPAddr).Port
		require.NoError(t, ln.Close())

		mgr := newTestManager(t)
		mgr.config.ProxyService = "cli-mcp-oc-proxy"
		mgr.config.AgentPort = closedPort
		mgr.SetHTTPClient(&http.Client{Timeout: 200 * time.Millisecond})
		mgr.cache.Set("inv-gone", "127.0.0.1", "missing-pod")

		_, err = mgr.ExecuteCommand(context.Background(), "inv-gone", "echo ok", 30)
		require.ErrorContains(t, err, "no ready endpoint")
		_, _, ok := mgr.cache.Get("inv-gone")
		assert.False(t, ok)
	})

	t.Run("stops waiting when the request is canceled", func(t *testing.T) {
		started := make(chan struct{})
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			select {
			case <-started:
			default:
				close(started)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"agent not assigned"}`))
		}))
		t.Cleanup(ts.Close)

		mgr := newTestManager(t)
		mgr.config.AgentPort = agentPortFromURL(t, ts.URL)
		mgr.SetHTTPClient(ts.Client())
		mgr.assignPoll = time.Second
		mgr.cache.Set("inv-cancel", "127.0.0.1", "pod-cancel")

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := mgr.ExecuteCommand(ctx, "inv-cancel", "echo ok", 30)
			errCh <- err
		}()
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("exec request did not start")
		}
		cancel()
		select {
		case err := <-errCh:
			require.Error(t, err)
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(time.Second):
			t.Fatal("exec did not return after cancel")
		}
	})
}
