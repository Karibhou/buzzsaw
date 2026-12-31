`buzzsaw serve --api-url` now applies to `/v1/unstick` and `/v1/loop` as well.
Before, those two endpoints always read github.com with a github.com
credential, so a GitHub Enterprise deployment got 404s or, worse, the answer
for a same-named public repository.
