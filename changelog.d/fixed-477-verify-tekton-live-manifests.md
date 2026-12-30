The live Tekton job now installs Tekton Pipelines and Triggers from
pinned versioned manifest URLs (pipeline v1.6.0, triggers v0.34.0) and
checks each manifest's sha256 against digests recorded in the workflow
before applying anything to the kind cluster. The upstream bucket serves
its latest/ paths from whichever release is newest and publishes no
checksum sidecar next to the manifests, so before, every matching pull
request applied whatever the bucket happened to serve, unverified, and
two runs a week apart could install different software. Bumping the
pinned versions is now a deliberate, reviewed change, made the same way
as the kubeconform pin in ci.yml.
