# Intel GPU device plugin：按 Pod 注解绑定 GPU —— 镜像构建与部署

本文用 <https://github.com/aslanxie/intel-device-plugins-for-kubernetes/tree/release-0.37>
（上游 `v0.37.3` + 3 个提交）构建的插件替换默认的 Intel GPU device plugin。替换后，容器拿到的 GPU
由外部调度器写在 Pod 注解里（例如 `tencent.com/gpu-index: "0,1"`），而不是 kubelet 挑选的设备。

```
kubelet Allocate(ctx, req)            ctx gRPC metadata: pod-uid=<UID>
  -> 插件: GET https://$NODE_IP:10250/pods   (ServiceAccount token, RBAC nodes/proxy 或 nodes/pods)
  -> Pod <UID> 注解 tencent.com/gpu-index="0,1"  (按 PCI 地址排序的序号，或 PCI 地址)
  -> 只挂载这些 GPU 的 /dev/dri 设备，设置 INTEL_GPU_INDICES / INTEL_GPU_PCI_BUS_IDS
```

严格模式，不回退：以下任一情况 `Allocate()` 直接失败：缺少 `pod-uid`、Pod 没有注解、注解里的 GPU 数量
与申请数量不一致、Pod 中有多于一个容器申请 GPU、注解指定的 GPU 不存在或不健康。
`gpu.intel.com/monitoring` 资源的申请（例如 xpumd）不受影响。

已于 2026-12-18 端到端验证（第 1-8 步 + 附录）：Kubernetes v1.37.3、containerd 2.2.1、
8 张 Intel GPU（xe 驱动）、上游 kubelet。

## 0. 前提条件

| 项 | 要求 |
|---|---|
| 集群 | Kubernetes 已运行**默认**的 Intel GPU 插件，例如用 `kubectl apply -k 'https://github.com/intel/intel-device-plugins-for-kubernetes/deployments/gpu_plugin?ref=v0.37.3'` 安装（DaemonSet `intel-gpu-plugin`，命名空间 `default`）。不能装有 Intel GPU DRA driver，也不能由 operator 的 `GpuDevicePlugin` CR 管理插件（operator 会把改动还原）。 |
| kubelet | 必须在 `Allocate()` 的 gRPC metadata 中以 `pod-uid` 传入 Pod UID。**上游 kubelet 不会传**；使用上游 kubelet 时，所有带注解的 GPU Pod 都会被拒绝（`UnexpectedAdmissionError`）。 |
| 调度器 | 对每个申请 `gpu.intel.com/xe`的 Pod，在 Pod 绑定到节点**之前**写好注解。 |
| 构建机 | Linux，`git`、`make`、`cpp`、Docker（或 podman/buildah），能访问 GitHub、Go modules 以及基础镜像（`golang:1.27-trixie`、`gcr.io/distroless/static`）。 |
| 管理机 | 具有 cluster-admin 权限的 `kubectl`。 |

## 1. 获取源码

```bash
git clone -b release-0.37 https://github.com/aslanxie/intel-device-plugins-for-kubernetes.git
cd intel-device-plugins-for-kubernetes
git log --oneline -4
# 0e4683aa gpu: add deployment overlays for Pod annotation pinning
# dc94423e gpu: allocate GPUs from a scheduler-written Pod annotation
# f820bde4 deviceplugin: add optional ContextAllocator interface
# a90d92ee Merge pull request #2420 from tkatila/prep-0.37.3        <- 上游 v0.37.3
```

## 2. 构建镜像

单元测试（可选，在 Go 构建镜像中运行）：

```bash
docker run --rm --network=host -u "$(id -u):$(id -g)" -v "$PWD":/src -w /src \
  -e HOME=/tmp -e GOPATH=/tmp/go -e GOCACHE=/tmp/gocache -e GOFLAGS=-buildvcs=false \
  -e http_proxy -e https_proxy -e no_proxy \
  golang:1.27-trixie go test ./cmd/gpu_plugin/... ./pkg/deviceplugin/...
```

用上游 Makefile 构建镜像（与官方发布版本相同的 Dockerfile 和基础镜像）：

```bash
REG=registry.example.com/intel/          # 你的镜像仓库/项目，末尾带 '/'
TAG=0.37.3-podanno.1
GOLICENSES_VERSION=$(sed -n 's/^GOLICENSES_VERSION ?= *//p' Makefile)    # v1.6.0
make intel-gpu-plugin REG=$REG TAG=$TAG \
  EXTRA_BUILD_ARGS="--build-arg GOLICENSES_VERSION=$GOLICENSES_VERSION --network=host --build-arg http_proxy=$http_proxy --build-arg https_proxy=$https_proxy"
docker image ls ${REG}intel-gpu-plugin:$TAG
```

`GOLICENSES_VERSION` 必须传入（否则构建报错 `go-licenses@: version must not be empty`）；
`--network=host` 和代理参数只在需要代理时使用。产出镜像为 `${REG}intel-gpu-plugin:${TAG}`。

## 3. 将镜像分发到每个 GPU 节点

方式 A，使用镜像仓库：

```bash
docker push ${REG}intel-gpu-plugin:$TAG
```

方式 B，无镜像仓库（containerd 节点）：

```bash
docker save ${REG}intel-gpu-plugin:$TAG -o intel-gpu-plugin-$TAG.tar
# 将 tar 拷贝到每个 GPU 节点，然后在节点上执行：
sudo ctr -n k8s.io images import intel-gpu-plugin-$TAG.tar
sudo crictl images | grep intel-gpu-plugin
```

DaemonSet 使用 `imagePullPolicy: IfNotPresent`，导入的镜像会被直接使用。

## 4. 记录当前（默认）插件

```bash
kubectl get daemonset -A | grep -i gpu-plugin
kubectl -n default get daemonset intel-gpu-plugin -o yaml > default-gpu-plugin.yaml   # 用于回滚
kubectl -n default get daemonset intel-gpu-plugin -o jsonpath='{.spec.template.spec.containers[0].args}{"\n"}{.spec.template.spec.nodeSelector}{"\n"}'
```

记下除 `-prefix=/host` 之外的参数（例如 `-enable-monitoring`、`-shared-dev-num=N`、`-allocation-policy`）
以及 nodeSelector，第 5 步需要沿用。这里 `-shared-dev-num` > 1 没有意义，因为决定用哪张卡的是注解，
而不是设备 ID。

## 5. 创建站点 overlay

分支中带有两个 overlay，都部署到 `kube-system`，并添加 `-gpu-index-annotation`、
`-kubelet-insecure-tls` 参数和 `NODE_IP` 环境变量：

| Overlay | 访问 kubelet 的凭据 | RBAC |
|---|---|---|
| `pod-annotation`（默认，与接入文档一致） | 长期有效的 token Secret `kubelet-reader-secret-token` -> 环境变量 `KUBELET_TOKEN` | `nodes/proxy`、`pods`：get、list |
| `pod-annotation-least-privilege` | 投射的、自动轮换的 ServiceAccount token | `nodes/pods`：get（需要 `KubeletFineGrainedAuthz`，K8s 1.33 起默认开启） |

创建 `deployments/gpu_plugin/overlays/site/kustomization.yaml`：

```yaml
resources:
  - ../pod-annotation              # 或 ../pod-annotation-least-privilege
images:
  - name: intel/intel-gpu-plugin
    newName: registry.example.com/intel/intel-gpu-plugin    # = ${REG}intel-gpu-plugin
    newTag: 0.37.3-podanno.1
patches:
  - target: {kind: DaemonSet, name: intel-gpu-plugin}
    patch: |-
      # ../pod-annotation 生成的参数: [0] -prefix=/host [1] -gpu-index-annotation=tencent.com/gpu-index [2] -kubelet-insecure-tls
      - {op: replace, path: /spec/template/spec/containers/0/args/1, value: "-gpu-index-annotation=tencent.com/gpu-index"}
      # 沿用默认插件的参数（第 4 步），例如：
      - {op: add, path: /spec/template/spec/containers/0/args/-, value: "-enable-monitoring"}
      # 如果默认插件使用了 NFD nodeSelector：
      # - {op: add, path: /spec/template/spec/nodeSelector/intel.feature.node.kubernetes.io~1gpu, value: "true"}
```

检查渲染结果：

```bash
kubectl kustomize deployments/gpu_plugin/overlays/site | less
```

**kubelet TLS。** 设置 `-kubelet-insecure-tls` 是因为 kubeadm 默认的 kubelet 服务证书是自签名的。
如果 kubelet 服务证书由集群 CA 签发（`serverTLSBootstrap: true` 且 CSR 已批准），请使用 least-privilege
overlay（它会挂载集群 CA），并在 patch 中**最前面**加上
`- {op: remove, path: /spec/template/spec/containers/0/args/2}` 去掉该参数。
使用 `pod-annotation` overlay 时，则需挂载 CA 证书并传入 `-kubelet-ca-file=<path>`。

## 6. 切换

正在运行的 GPU Pod 保留已分配的设备，只影响新建的 Pod。

```bash
kubectl -n default delete daemonset intel-gpu-plugin --wait=true
kubectl apply -k deployments/gpu_plugin/overlays/site
kubectl -n kube-system rollout status daemonset/intel-gpu-plugin --timeout=180s
```

不要让两个插件同时运行：它们会在同一个 kubelet socket 上注册 `gpu.intel.com/xe`。

## 7. 验证

```bash
# 插件以新模式运行
kubectl -n kube-system get pods -l app=intel-gpu-plugin -o wide
kubectl -n kube-system logs ds/intel-gpu-plugin | grep 'Annotation GPU pinning enabled'
#   Annotation GPU pinning enabled: podUIDKey="pod-uid" resources=[gpu.intel.com/xe gpu.intel.com/i915] annotation="tencent.com/gpu-index"

# 资源仍然正常上报
kubectl get nodes -o custom-columns='NODE:.metadata.name,XE:.status.allocatable.gpu\.intel\.com/xe,MON:.status.allocatable.gpu\.intel\.com/monitoring'

# 插件的 ServiceAccount 有权读取 kubelet /pods
kubectl auth can-i get nodes --subresource=proxy --as=system:serviceaccount:kube-system:kubelet-reader   # pod-annotation: yes
kubectl auth can-i get nodes --subresource=pods  --as=system:serviceaccount:kube-system:kubelet-reader   # least-privilege: yes
```

注解使用的 GPU 编号（序号 = 按 PCI 地址排序后的位置），在节点上查看：

```bash
for d in /sys/class/drm/card[0-9]*; do
  [[ $d == *-* || $(cat $d/device/vendor) != 0x8086 ]] && continue
  echo "$(basename $(readlink -f $d/device)) $(basename $d)"
done | sort | nl -v0
```

测试 Pod（需要会传 pod-uid 的 kubelet）。生产环境中由调度器写注解，这里手工指定：

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: gpu-pin-test
  annotations:
    tencent.com/gpu-index: "0,1"        # 或 "0000:1a:00.0,0000:1e:00.0"
spec:
  nodeName: <gpu-node>
  restartPolicy: Never
  containers:
  - name: main
    image: busybox:1.36
    command: ["sh", "-c", "ls /dev/dri; env | grep INTEL_GPU; sleep 3600"]
    resources:
      limits:
        gpu.intel.com/xe: 2
```

```bash
kubectl apply -f gpu-pin-test.yaml
kubectl logs gpu-pin-test
#   只有注解指定的两张 GPU 的 card*/renderD*
#   INTEL_GPU_INDICES=0,1
#   INTEL_GPU_PCI_BUS_IDS=0000:1a:00.0,0000:1e:00.0
kubectl delete pod gpu-pin-test
```

使用上游 kubelet 时，同一个 Pod 会失败（phase `Failed`，reason `UnexpectedAdmissionError`）：
`Pod was rejected: Allocate failed due to rpc error: code = Unknown desc = missing required gRPC metadata "pod-uid" in Allocate context`。
这是预期行为；可以用附录中的方法单独验证插件。

## 8. 回滚

```bash
kubectl delete -k deployments/gpu_plugin/overlays/site --ignore-not-found --wait=true
kubectl apply -k 'https://github.com/intel/intel-device-plugins-for-kubernetes/deployments/gpu_plugin?ref=v0.37.3'
# 或恢复切换前保存的对象：kubectl apply -f default-gpu-plugin.yaml
kubectl -n default rollout status daemonset/intel-gpu-plugin
```

## 9. 故障排查

错误会出现在 Pod 事件（`UnexpectedAdmissionError`）和插件日志中。

| 报错信息 | 原因 / 处理 |
|---|---|
| `missing required gRPC metadata "pod-uid"` | kubelet 没有传 Pod UID（上游 kubelet），或使用了其他 key：设置 `-pod-uid-metadata-key`。 |
| `failed to resolve pod UID ... from local kubelet: ... 401/403` | token 或 RBAC 问题：检查 `kubelet-reader` ServiceAccount、Secret，以及上面的 `auth can-i` 命令。 |
| `failed to resolve pod UID ... x509: ...` | kubelet 服务证书不受信任：见第 5 步的 kubelet TLS 说明。 |
| `failed to resolve pod UID ...: pod UID ... not found in local kubelet` | 该节点 kubelet（尚）不知道此 Pod；检查 `nodeName`。 |
| `pod ... is missing required annotation` | 调度器没有在绑定前写好注解，或注解 key 与 `-gpu-index-annotation` 不一致。 |
| `annotation ... specifies N GPUs, but the container requested M` | 注解中的 GPU 数量必须等于 `gpu.intel.com/xe` 的 limit。 |
| `requests GPUs in N containers` | 每个 Pod 只支持一个申请 GPU 的容器。 |
| `requested GPU index N does not exist` / `is unhealthy` / `neither a valid index nor a known PCI BDF` | 序号/地址错误，或该 GPU 已消失或不健康。某张 GPU 从 PCI 总线掉线后其后的序号会整体前移；建议注解使用 PCI 地址。 |
| 日志中没有 `Annotation GPU pinning enabled`，或报 `NODE_IP` 错误 | 镜像不对（仍是默认镜像）或 overlay 未生效。 |

## 附录：在没有 pod-uid kubelet 的环境中验证插件

模拟会传 pod-uid 的 kubelet，直接在插件 socket 上调用 `Allocate()`。`Allocate()` 不保存状态，
因此不会占用或改动任何 GPU。在克隆的仓库中构建客户端：

```bash
mkdir -p hack/podanno-smoke
cat > hack/podanno-smoke/main.go <<'EOF'
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

func main() {
	socket := flag.String("socket", "/var/lib/kubelet/device-plugins/gpu.intel.com-xe.sock", "plugin socket")
	podUID := flag.String("pod-uid", "", "Pod UID sent as gRPC metadata (empty: none)")
	key := flag.String("pod-uid-key", "pod-uid", "gRPC metadata key")
	ids := flag.String("device-ids", "", "kubelet device IDs, e.g. card1-0")
	flag.Parse()

	conn, err := grpc.NewClient("unix://"+*socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		fmt.Println("DIAL_ERROR", err)
		os.Exit(1)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if *podUID != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, *key, *podUID)
	}
	resp, err := pluginapi.NewDevicePluginClient(conn).Allocate(ctx, &pluginapi.AllocateRequest{
		ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: strings.Split(*ids, ",")}},
	})
	if err != nil {
		fmt.Println("ALLOCATE_ERROR", err)
		os.Exit(1)
	}
	for _, c := range resp.ContainerResponses {
		for _, d := range c.Devices {
			fmt.Println("DEVICE", d.HostPath)
		}
		keys := make([]string, 0, len(c.Envs))
		for k := range c.Envs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("ENV %s=%s\n", k, c.Envs[k])
		}
	}
}
EOF
docker run --rm --network=host -u "$(id -u):$(id -g)" -v "$PWD":/src -w /src \
  -e HOME=/tmp -e GOPATH=/tmp/go -e GOCACHE=/tmp/gocache -e GOFLAGS=-buildvcs=false -e CGO_ENABLED=0 \
  -e http_proxy -e https_proxy -e no_proxy \
  golang:1.27-trixie go build -o hack/podanno-smoke/podanno-smoke ./hack/podanno-smoke
```

在 GPU 节点上创建一个带注解、但**不申请** GPU 的 Pod（kubelet 会正常接纳），再用它的 UID 调用
`Allocate()`。如果在其他机器上构建，先把 `podanno-smoke` 拷贝到该节点。
`-device-ids` 必须是插件上报过的设备 ID（`<cardN>-0`，`cardN` 为 `/sys/class/drm` 中任一 Intel 卡）；
它们只决定数量，实际 GPU 由注解决定。

```bash
kubectl run podanno-smoke --image=registry.k8s.io/pause:3.10.1 --restart=Never \
  --overrides='{"spec":{"nodeName":"<gpu-node>"}}' --annotations=tencent.com/gpu-index=0000:1a:00.0
kubectl wait --for=condition=Ready pod/podanno-smoke
UID_=$(kubectl get pod podanno-smoke -o jsonpath='{.metadata.uid}')

# 在 GPU 节点上：kubelet 风格的 ID 是 card7-0，但注解选中的是 0000:1a:00.0 (card1)
sudo ./podanno-smoke -pod-uid "$UID_" -device-ids card7-0
#   DEVICE /dev/dri/card1
#   DEVICE /dev/dri/renderD128
#   ENV INTEL_GPU_INDICES=0
#   ENV INTEL_GPU_PCI_BUS_IDS=0000:1a:00.0
sudo ./podanno-smoke -device-ids card7-0
#   ALLOCATE_ERROR rpc error: code = Unknown desc = missing required gRPC metadata "pod-uid" in Allocate context

# 按序号指定两张 GPU
kubectl annotate pod podanno-smoke --overwrite tencent.com/gpu-index=0,1
sudo ./podanno-smoke -pod-uid "$UID_" -device-ids card5-0,card6-0
#   DEVICE /dev/dri/card1 ... /dev/dri/card2 ...
#   ENV INTEL_GPU_INDICES=0,1
#   ENV INTEL_GPU_PCI_BUS_IDS=0000:1a:00.0,0000:1e:00.0

kubectl delete pod podanno-smoke
```
