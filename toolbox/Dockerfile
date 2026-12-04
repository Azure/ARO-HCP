ARG PLATFORM

# Builder: the same Microsoft Go FIPS toolchain as every other in-repo image.
# The kubectl entry point is toolbox/main.go (a copy of upstream's
# k8s.io/kubernetes/cmd/kubectl/kubectl.go), compiled from this repository's
# vendored k8s.io/kubectl — no prebuilt upstream binary, no network fetch.
FROM --platform=${PLATFORM} mcr.microsoft.com/oss/go/microsoft/golang:1.26-azurelinux3.0 AS builder
ENV GOTOOLCHAIN=local GOWORK=/app/go.work GOFLAGS=-mod=vendor GOPROXY=off
WORKDIR /app
COPY . .
ARG ARO_HCP_REVISION
ARG ARO_HCP_COMMIT_TIME
ENV CGO_ENABLED=1 GOFIPS140=latest
# The reported client version is derived from vendor/modules.txt (v0.37.1 ->
# v1.37.1) and stamped with its major and minor components, so kubectl reports
# the Kubernetes version that matches the code that was built and never
# triggers a false client/server skew warning. Reading the vendored module list
# keeps this step offline; `go list -m` needs the module graph, which the
# builder image's empty module cache cannot supply. The ARO-HCP revision is
# recorded separately in the image labels, not misrepresented as a Kubernetes
# commit. The build fails unless the binary carries the FIPS build provenance.
RUN KUBECTL_VERSION=$(grep -E '^# k8s.io/kubectl ' vendor/modules.txt | cut -d' ' -f3) && \
    test -n "${KUBECTL_VERSION}" && \
    KUBERNETES_VERSION="v1.${KUBECTL_VERSION#v0.}" && \
    KUBERNETES_MINOR="${KUBERNETES_VERSION#v1.}" && \
    KUBERNETES_MINOR="${KUBERNETES_MINOR%%.*}" && \
    go test ./toolbox/... && \
    go run ./toolbox/cmd/verify-skew ./config/config.yaml "${KUBECTL_VERSION}" && \
    go build -trimpath \
      -ldflags "-s -w \
        -X k8s.io/client-go/pkg/version.gitVersion=${KUBERNETES_VERSION} \
        -X k8s.io/client-go/pkg/version.gitMajor=1 \
        -X k8s.io/client-go/pkg/version.gitMinor=${KUBERNETES_MINOR} \
        -X k8s.io/component-base/version.gitVersion=${KUBERNETES_VERSION} \
        -X k8s.io/component-base/version.gitMajor=1 \
        -X k8s.io/component-base/version.gitMinor=${KUBERNETES_MINOR}" \
      -o /out/kubectl github.com/Azure/ARO-HCP/toolbox && \
    /out/kubectl version --client -o json > /tmp/kubectl-version.json && \
    grep -q "\"gitVersion\": \"${KUBERNETES_VERSION}\"" /tmp/kubectl-version.json && \
    grep -q "\"major\": \"1\"" /tmp/kubectl-version.json && \
    grep -q "\"minor\": \"${KUBERNETES_MINOR}\"" /tmp/kubectl-version.json && \
    go version -m /out/kubectl | grep -q 'GOFIPS140=latest' && \
    go version -m /out/kubectl | grep -q 'microsoft_systemcrypto=1' && \
    go version -m /out/kubectl | grep -q 'CGO_ENABLED=1'

# Runtime image: azurelinux base provides bash, coreutils and the FIPS
# OpenSSL provider (symcryptprovider) that the Microsoft Go crypto boundary
# requires. Consumers (mgmt-fixes jobs, ACM finalize jobs, the Velero install
# job, the arobit cert-watchdog) need exactly a shell and kubectl, including
# `kubectl kustomize`.
FROM --platform=${PLATFORM} mcr.microsoft.com/azurelinux/base/core:3.0
USER 65532:65532
COPY --from=builder /out/kubectl /usr/local/bin/kubectl
ARG ARO_HCP_REVISION
ARG ARO_HCP_COMMIT_TIME
LABEL vcs-ref="${ARO_HCP_REVISION}"
LABEL vcs-ref-time="${ARO_HCP_COMMIT_TIME}"
LABEL vcs-url="https://github.com/Azure/ARO-HCP"
ENTRYPOINT ["/usr/local/bin/kubectl"]
