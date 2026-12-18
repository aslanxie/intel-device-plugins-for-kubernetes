// Copyright 2026 Intel Corporation. All Rights Reserved.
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

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dpapi "github.com/intel/intel-device-plugins-for-kubernetes/pkg/deviceplugin"
	"google.golang.org/grpc/metadata"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

const testResource = "gpu.intel.com/xe"

// sampleInventory is deliberately unsorted; updateInventory numbers it by PCI BDF:
// 0 = card1 (0000:1a:00.0, unhealthy), 1 = card7 (0000:ba:00.0), 2 = card8 (0000:be:00.0).
func sampleInventory() []indexedGPU {
	return []indexedGPU{
		{
			CardName: "card8", RenderName: "renderD135", PCIBusID: "0000:be:00.0", Health: pluginapi.Healthy,
			DevSpecs: []pluginapi.DeviceSpec{
				{HostPath: "/dev/dri/card8", ContainerPath: "/dev/dri/card8", Permissions: "rw"},
				{HostPath: "/dev/dri/renderD135", ContainerPath: "/dev/dri/renderD135", Permissions: "rw"},
			},
		},
		{
			CardName: "card1", RenderName: "renderD128", PCIBusID: "0000:1a:00.0", Health: pluginapi.Unhealthy,
			DevSpecs: []pluginapi.DeviceSpec{{HostPath: "/dev/dri/card1", ContainerPath: "/dev/dri/card1", Permissions: "rw"}},
		},
		{
			CardName: "card7", RenderName: "renderD134", PCIBusID: "0000:ba:00.0", Health: pluginapi.Healthy,
			DevSpecs: []pluginapi.DeviceSpec{
				{HostPath: "/dev/dri/card7", ContainerPath: "/dev/dri/card7", Permissions: "rw"},
				{HostPath: "/dev/dri/renderD134", ContainerPath: "/dev/dri/renderD134", Permissions: "rw"},
			},
		},
	}
}

func gpuContainer(name string, count int64) corev1.Container {
	return corev1.Container{
		Name: name,
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceName(testResource): *resource.NewQuantity(count, resource.DecimalSI)},
		},
	}
}

func testPod(name, uid string, anno map[string]string, containers ...corev1.Container) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", UID: types.UID(uid), Annotations: anno},
		Spec:       corev1.PodSpec{Containers: containers},
	}
}

func withUID(uid string) context.Context {
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs("pod-uid", uid))
}

func allocReq(ids ...string) *pluginapi.AllocateRequest {
	return &pluginapi.AllocateRequest{ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: ids}}}
}

func TestAllocateByPodUID(t *testing.T) {
	const token = "test-kubelet-bearer-token-123"
	const pinnedUID = "9f0b4e2a-1c3d-4e5f-8a6b-7c8d9e0f1a2b"
	const bdfUID = "22222222-3333-4444-5555-666666666666"
	const unannotatedUID = "11111111-2222-3333-4444-555555555555"
	const unhealthyUID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	const twoContainersUID = "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"
	anno := "tencent.com/gpu-index"

	pods := corev1.PodList{Items: []corev1.Pod{
		testPod("pod-pinned", pinnedUID, map[string]string{anno: "1,2"}, gpuContainer("app", 2)),
		testPod("pod-bdf", bdfUID, map[string]string{anno: "0000:BE:00.0"}, gpuContainer("app", 1)),
		testPod("pod-unannotated", unannotatedUID, nil, gpuContainer("app", 1)),
		testPod("pod-unhealthy", unhealthyUID, map[string]string{anno: "0"}, gpuContainer("app", 1)),
		testPod("pod-two", twoContainersUID, map[string]string{anno: "1,2"}, gpuContainer("a", 1), gpuContainer("b", 1)),
	}}

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/pods" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pods)
	}))
	defer ts.Close()

	t.Setenv(kubeletTokenEnvVar, token)
	kc, err := newKubeletClient(ts.URL+"/pods", "", true)
	if err != nil {
		t.Fatalf("newKubeletClient failed: %v", err)
	}

	a := &annotationAllocator{
		kubelet:            kc,
		podUIDMetadataKey:  defaultPodUIDMetadataKey,
		resourceNames:      []string{testResource},
		indexAnnotationKey: anno,
	}
	a.updateInventory(sampleInventory())

	// kubelet's device IDs are only a count; the annotation decides the cards.
	resp, err := a.Allocate(withUID(pinnedUID), allocReq("card8-0", "card1-0"))
	if err != nil {
		t.Fatalf("Allocate failed: %v", err)
	}
	if got := resp.ContainerResponses[0].Envs[envGPUIndices]; got != "1,2" {
		t.Fatalf("expected INTEL_GPU_INDICES=1,2, got %q", got)
	}
	if got := resp.ContainerResponses[0].Envs[envGPUPCIBusIDs]; got != "0000:ba:00.0,0000:be:00.0" {
		t.Fatalf("unexpected PCI bus IDs: %q", got)
	}

	resp, err = a.Allocate(withUID(bdfUID), allocReq("card7-0"))
	if err != nil {
		t.Fatalf("Allocate by PCI BDF failed: %v", err)
	}
	if got := resp.ContainerResponses[0].Envs[envGPUIndices]; got != "2" {
		t.Fatalf("expected INTEL_GPU_INDICES=2 for 0000:be:00.0, got %q", got)
	}
	if got := resp.ContainerResponses[0].Devices[0].HostPath; got != "/dev/dri/card8" {
		t.Fatalf("expected /dev/dri/card8 for 0000:be:00.0, got %q", got)
	}

	for _, tc := range []struct {
		name string
		ctx  context.Context
		req  *pluginapi.AllocateRequest
		want string
	}{
		{"missing pod-uid", context.Background(), allocReq("card7-0"), "missing required gRPC metadata"},
		{"comma-separated pod-uid", withUID(pinnedUID + "," + unannotatedUID), allocReq("card7-0"), "single Pod UID"},
		{"unknown pod", withUID("deadbeef-0000-0000-0000-000000000000"), allocReq("card7-0"), "not found"},
		{"missing annotation", withUID(unannotatedUID), allocReq("card7-0"), "missing required annotation"},
		{"unhealthy card", withUID(unhealthyUID), allocReq("card7-0"), "is unhealthy"},
		{"count mismatch", withUID(pinnedUID), allocReq("card7-0"), "specifies 2 GPUs"},
		{"two GPU containers", withUID(twoContainersUID), allocReq("card7-0"), "exactly one GPU container"},
	} {
		_, err := a.Allocate(tc.ctx, tc.req)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: expected error containing %q, got %v", tc.name, tc.want, err)
		}
		if _, isDefault := err.(*dpapi.UseDefaultMethodError); isDefault {
			t.Errorf("%s: must not fall back to default allocation", tc.name)
		}
	}

	// The monitoring resource ("all") does not need pod-uid.
	if _, err := a.Allocate(context.Background(), allocReq("all")); err == nil {
		t.Fatalf("expected UseDefaultMethodError for monitoring resource")
	} else if _, ok := err.(*dpapi.UseDefaultMethodError); !ok {
		t.Fatalf("expected UseDefaultMethodError for monitoring resource, got %v", err)
	}

	// Without KUBELET_TOKEN the mounted ServiceAccount token is used.
	t.Setenv(kubeletTokenEnvVar, "")
	kc.tokenFile = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(kc.tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := kc.GetPodByUID(context.Background(), pinnedUID); err != nil {
		t.Fatalf("ServiceAccount token fallback failed: %v", err)
	}
}

func TestKubeletClientTLSAndAddress(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(corev1.PodList{Items: []corev1.Pod{testPod("p", "uid-1", nil)}})
	}))
	defer ts.Close()
	t.Setenv(kubeletTokenEnvVar, "tok")

	caFile := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	kc, err := newKubeletClient(ts.URL+"/pods", caFile, false)
	if err != nil {
		t.Fatalf("newKubeletClient with CA failed: %v", err)
	}
	if _, err := kc.GetPodByUID(context.Background(), "uid-1"); err != nil {
		t.Fatalf("verified TLS request failed: %v", err)
	}

	// httptest servers all share one built-in cert, so build an unrelated CA.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other-ca"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	otherCA := filepath.Join(t.TempDir(), "other.crt")
	if err := os.WriteFile(otherCA, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	kc, err = newKubeletClient(ts.URL+"/pods", otherCA, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kc.GetPodByUID(context.Background(), "uid-1"); err == nil {
		t.Fatalf("expected TLS verification failure with the wrong CA")
	}

	t.Setenv(nodeIPEnvVar, "")
	if _, err := newKubeletClient("", "", true); err == nil {
		t.Fatalf("expected error when NODE_IP and -kubelet-pods-url are both empty")
	}
	t.Setenv(nodeIPEnvVar, "fd00::1")
	kc, err = newKubeletClient("", "", true)
	if err != nil {
		t.Fatalf("newKubeletClient with NODE_IP failed: %v", err)
	}
	if kc.podsURL != "https://[fd00::1]:10250/pods" {
		t.Fatalf("unexpected kubelet URL %q", kc.podsURL)
	}
}
