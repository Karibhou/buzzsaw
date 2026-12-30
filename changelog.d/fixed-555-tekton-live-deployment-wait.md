The `tekton-live` CI job no longer fails spuriously in its setup when the
Tekton Triggers controller has not yet created the `el-buzzsaw-queue`
Deployment. That Deployment is not in `test/live/tekton.yaml`: the
controller creates it while reconciling the recipe's EventListener, and
`kubectl wait` errors at once with NotFound when the object is missing, so
the step's wait spent none of its 180 second budget on the creation window
and the job failed whenever the apply landed inside the controller's
warm-up, before the Go test even started. The wait now retries around that
window with a short per-attempt budget, the same shape as the GitLab token
step's retry in the same workflow, and then probes once more with the full
budget, so the step still fails when the Deployment never goes Available.
Closes hivecommons/buzzsaw#555.
