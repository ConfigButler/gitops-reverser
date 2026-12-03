# Sign in as yourself, keep your name on the change

When Alice changes a setting in a portal, the Git history should name Alice. That starts with the
request the portal sends to Kubernetes. If every request uses the portal's service account, that
account is the identity Kubernetes records, however many people are signed in to the portal.

GitOps Reverser takes the author from the API server's audit event. Connect your identity provider
to Kubernetes with OpenID Connect (OIDC), send each person's requests with their own credential,
and their identity can follow the change into Git.

This walkthrough covers authentication: who made the request. RBAC decides what that person may
do and deserves its own article. It still applies throughout; signing in grants no permission to
edit an object.

## The API server already has the parts

Kubernetes provides [OIDC authentication](https://kubernetes.io/docs/reference/access-authn-authz/authentication/)
and an audit webhook. GitOps Reverser uses those standard `kube-apiserver` features. It has no
separate user database and does not contact your identity provider.

These are built-in capabilities, but connecting an issuer and delivering audit events require
configuration. Installing GitOps Reverser alone does not turn them on.

The path for a portal edit looks like this:

```text
Alice signs in with the identity provider
  -> the portal sends her ID token with a Kubernetes request
  -> kube-apiserver authenticates Alice and checks her permissions
  -> the accepted edit produces an audit event and a watched object change
  -> GitOps Reverser matches them and writes a commit with Alice as its author
```

The Git committer remains the configured GitOps Reverser identity. Alice needs permission to
change the Kubernetes object; the operator holds the credentials for pushing the commit.

## 1. Prepare a small example

Start with a working [Git mirror](../../README.md#quick-start) and a disposable namespace named
`shop`. Its `ConfigMap` objects must be covered by a ready `GitTarget` and a `WatchRule` or
`ClusterWatchRule`. Have the cluster administrator grant your test user permission to create,
patch, and delete those objects.

For the configuration below, use Kubernetes 1.34 or later and control-plane access to mount files
and set API server flags. On a managed control plane, check whether the provider exposes both
OIDC configuration and audit webhook delivery before following these steps.

Register a login client with your identity provider. The examples use issuer
`https://idp.example.com` and client ID `kubernetes`; replace both with your values. Configure the
client's redirect URIs for your chosen login tool and request the `openid`, `profile`, and `email`
scopes. Check that the issued ID token contains `sub`, `name`, `email`, and `email_verified`, and
that its `aud` matches the audience configured below.

## 2. Tell Kubernetes which identity to accept

Save this as `authentication-config.yaml` on each control-plane node, using your distribution's
file and mount configuration:

```yaml
apiVersion: apiserver.config.k8s.io/v1
kind: AuthenticationConfiguration
jwt:
  - issuer:
      url: https://idp.example.com
      audiences: [kubernetes]
    claimMappings:
      username:
        claim: sub
        prefix: "oidc:"
      extra:
        - key: configbutler.ai/claims/display-name
          valueExpression: 'has(claims.name) ? claims.name : ""'
        - key: configbutler.ai/claims/email
          valueExpression: >-
            has(claims.email) && has(claims.email_verified) && claims.email_verified == true
            ? claims.email : ""
```

The [authentication configuration API](https://kubernetes.io/docs/reference/config-api/apiserver-config.v1/)
maps token claims into the Kubernetes user identity. Here, `sub` gives Alice a stable username
such as `oidc:248289761001`. Keep that mapping stable when adding permission bindings. The two
`extra` entries supply the display name and verified email GitOps Reverser reads for Git authorship.
Missing optional claims leave those entries empty.

Mount the file into every API server and point this flag at its path inside the process:

```text
--authentication-config=/etc/kubernetes/authentication-config.yaml
```

Merge with any existing authentication configuration. If migrating from `--oidc-*` flags, move
their settings into the file and remove those flags: Kubernetes rejects using both mechanisms
together. Roll out through your distribution's control-plane procedure and verify each API server
is ready before continuing.

## 3. Check who Kubernetes sees

For a command-line check, install [kubelogin](https://github.com/int128/kubelogin), the
`kubectl oidc-login` plugin, and follow its
[setup guide](https://github.com/int128/kubelogin/blob/master/docs/setup.md) for your provider.
Add a dedicated user to your kubeconfig, keeping the existing cluster endpoint and CA:

```yaml
users:
  - name: shop-user
    user:
      exec:
        apiVersion: client.authentication.k8s.io/v1
        command: kubectl
        interactiveMode: IfAvailable
        args:
          - oidc-login
          - get-token
          - --oidc-issuer-url=https://idp.example.com
          - --oidc-client-id=kubernetes
          - --oidc-extra-scope=profile
          - --oidc-extra-scope=email
```

Create a context that uses this user, replacing `YOUR_CLUSTER_ENTRY` with the cluster entry in
your kubeconfig:

```bash
kubectl config set-context shop-oidc \
  --cluster=YOUR_CLUSTER_ENTRY --user=shop-user --namespace=shop
kubectl --context=shop-oidc auth whoami -o yaml
```

The plugin opens the browser for sign-in. Check the returned username and the two
`configbutler.ai/claims/` entries in `status.userInfo.extra`. A service-account name or an admin
identity means this request is using a different credential than intended.

Then check the permission needed for the example:

```bash
kubectl --context=shop-oidc auth can-i create configmaps -n shop
```

If the answer is `no`, the administrator needs to bind the intended permissions to the username
Kubernetes reported. This is the point where authentication hands over to RBAC.

## 4. Carry that identity from a browser

[krm-foyer](https://github.com/ConfigButler/krm-foyer) is an open-source project that provides OIDC
sign-in and a Kubernetes API proxy for browser applications. It forwards requests with the signed-in
user's credential. A settings portal can use it to preserve the same identity path as the CLI
example, without building its own login backend.

Follow the project's setup instructions to connect its OIDC client and Kubernetes endpoint. The
API server must accept the issuer and audience of the ID tokens that client obtains; a separate
browser client may need another accepted audience. In its development environment, `task demo`
runs an example application with Dex and an API server.

The project describes itself as a working prototype. Its README lists the current operating limits,
including one replica and sessions bounded by the ID token's lifetime. Use that status when
deciding where to try it.

The important test for any portal is the outgoing Kubernetes identity. Signing someone into the
page is only half the work: the API request must also carry their credential.

## 5. Follow one edit into Git

Enable audit delivery with the [author attribution setup guide](../attribution-setup-guide.md).
It walks through the Helm values, attribution transport, audit policy, and client certificates.
Configure every API server to send events to the receiver's named route with mutual TLS. Keep
the example's `ConfigMap` writes covered at `RequestResponse` level.

Use the OIDC context to make a fresh change after delivery is configured:

```bash
kubectl --context=shop-oidc -n shop create configmap identity-check \
  --from-literal=message=hello
kubectl --context=shop-oidc -n shop patch configmap identity-check \
  --type=merge -p '{"data":{"message":"hello from Alice"}}'
```

After the commit window closes, fetch the mirror's branch. Find the commit affecting
`identity-check` and inspect it:

```bash
git fetch origin
git show --no-patch --format=fuller COMMIT
```

With Alice's name and email mapped, its author identifies Alice. Its committer identifies the
operator. Repeat an edit through your portal to check that the browser preserves the same identity,
then delete the test object:

```bash
kubectl --context=shop-oidc -n shop delete configmap identity-check
```

## When the name is missing

A Kubernetes username in the author's name means a usable display-name claim was missing. An
address under `noreply.cluster.local` means a usable email claim was missing. Inspect `auth whoami`
and the claim mappings. OIDC enriches the Git identity; other Kubernetes authentication methods
can still identify authors.

An author of `unknown (attribution unresolved)` means attribution ran but could not identify the
actor. Check the audit route, policy coverage, and delivery using the attribution guide. If
attribution is disabled, both author and committer use the configured operator identity.

Once the name follows the change, add the reason too.
[Explain your change where you make it](explain-your-change.md) shows how a portal sends that
explanation in the same write.
