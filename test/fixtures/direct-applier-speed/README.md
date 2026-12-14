# Direct applier speed fixture

Seventy-five ConfigMaps whose `data.value` is a `${value}` token. The direct applier's speed
measurement (`internal/directapply/speed_test.go`) applies this folder twice: through Flux, with the
token substituted from the `Kustomization`'s `spec.postBuild.substitute`, so each round changes every
object without a new commit; and through the direct applier, with the value written into the files.
