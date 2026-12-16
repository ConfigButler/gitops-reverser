# folder-apply speed fixture

Seventy-five ConfigMaps whose `data.value` is a `${value}` token. The folder-apply speed
measurement (`internal/folderapply/speed_test.go`) applies this folder twice: through Flux, with the
token substituted from the `Kustomization`'s `spec.postBuild.substitute`, so each round changes every
object without a new commit; and through folder-apply, with the value written into the files.
