module github.com/Azure/ARO-HCP/tooling/depctl

go 1.26.0

require (
	github.com/Azure/ARO-HCP/tooling/github v0.0.0
	github.com/dusted-go/logging v1.3.0
	github.com/go-logr/logr v1.4.4
	github.com/google/go-github/v69 v69.2.0
	github.com/moby/buildkit v0.27.1
	github.com/spf13/cobra v1.10.2
	go.yaml.in/yaml/v3 v3.0.6
	golang.org/x/mod v0.41.0
	golang.org/x/sys v0.49.0
)

require (
	github.com/containerd/typeurl/v2 v2.3.0 // indirect
	github.com/google/go-querystring v1.2.0 // indirect
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/planetscale/vtprotobuf v0.6.1-0.20240319094008-0393e58bdf10 // indirect
	github.com/spf13/pflag v1.0.10 // indirect
	github.com/stretchr/testify v1.12.1 // indirect
	google.golang.org/protobuf v1.36.12 // indirect
)

replace github.com/Azure/ARO-HCP/tooling/github => ../github
