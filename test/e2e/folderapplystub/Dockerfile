# The stub FolderApplier of the FolderApplyClaim e2e spec. The binary is built on the host by the e2e
# Taskfile (_folder-apply-stub-image) and copied in; the base is the controller image's.
FROM gcr.io/distroless/static:debug@sha256:a97e59debfbb00f104068c1de7d9c6d4163abc117d437d97797ba31b14e9ce9f
COPY folder-apply-stub /folder-apply-stub
USER 65532:65532
ENTRYPOINT ["/folder-apply-stub"]
