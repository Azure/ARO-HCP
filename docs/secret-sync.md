# Secret Synchronization

This document describes how secrets are stored in this repository and deployed into ARO HCP Key Vaults.

## How It Works

Secrets (pull credentials, tokens, passwords, etc.) need to live in Azure Key Vaults so that pipelines and services can use them at runtime. But we also need them checked into the repo so deployments are reproducible. The solution is **envelope encryption**: secrets are encrypted locally and committed to [`dev-infrastructure/data/encryptedsecrets.yaml`](../dev-infrastructure/data/encryptedsecrets.yaml), then decrypted into the target Key Vault during deployment.

- An RSA key pair (`secretSyncKey`) lives in each environment's global Key Vault
- The private key never leaves the Key Vault
- You encrypt secrets locally using the public key and commit the ciphertext
- At deploy time, `global-pipeline.yaml` runs a `SecretSync` action that asks the Key Vault to decrypt using its private key and injects the plaintext as a Key Vault secret

The target key vaults (one per environment) in `encryptedsecrets.yaml` are:

| Key Vault | Environment |
|---|---|
| `arohcpdev-global` | dev |
| `arohcpint-global` | int |
| `arohcpstg2-global` | stg |
| `arohcpprod-global` | prod |

### Register vs Populate

| Command | Needs KV access? | What it does |
|---|---|---|
| `register` | No | Encrypts locally using the public key (pure math, no network required) |
| `populate` | Yes | Calls the KV crypto API to unwrap the DEK using the private key, then AES-decrypts locally and stores the plaintext in KV |

An SRE can run `register` from any machine, commit the result, and the deployment pipeline handles `populate` in the target environment where it has the necessary identity/permissions.

### Why Two Encryption Keys?

Each secret in `encryptedsecrets.yaml` has two fields: `data` and `dataEncryptionKey`. This is envelope encryption:

1. **Data Encryption Key (DEK)** — a random AES key generated per secret. It encrypts the actual secret content using AES-GCM. This is the `data` field.
2. **Key Encryption Key (KEK)** — the RSA key pair `secretSyncKey` that lives in the target Key Vault. The DEK is encrypted (wrapped) with the KEK's public key using RSA-OAEP-256. This is the `dataEncryptionKey` field.

Why not just RSA-encrypt the secret directly? RSA has a size limit (a few hundred bytes for RSA-2048). Envelope encryption removes that limit — the AES key is small enough for RSA, and AES can encrypt data of any size.

At deploy time, the `populate` command sends the wrapped DEK to Key Vault for unwrapping (the private RSA key never leaves Key Vault). Key Vault returns the plain DEK, and `populate` uses it locally to AES-decrypt the secret data, then stores the plaintext back into Key Vault as a regular secret.

```mermaid
sequenceDiagram
    participant SF as Secret File<br/>(source)
    participant SRE
    participant Tool as secret-sync register
    participant Repo as encryptedsecrets.yaml
    participant Pipeline as Deployment Pipeline
    participant KV as Target Key Vault

    Note over KV: RSA keypair "secretSyncKey"<br/>already exists

    SRE->>KV: Download public key (az keyvault key download)
    KV->>SRE: Public key PEM file

    Note over SF: Contains secret content

    SRE->>Tool: Run register with:<br/>• secret file<br/>• public key<br/>• target keyvault name
    Tool->>SF: Read secret content
    Tool->>Tool: Generate random AES key (DEK)
    Tool->>Tool: Encrypt secret with DEK (AES-GCM) → "data"
    Tool->>Tool: Wrap DEK with public key (RSA-OAEP-256) → "dataEncryptionKey"
    Tool->>Repo: Write both fields to encryptedsecrets.yaml

    Pipeline->>Repo: Read encrypted secrets
    Pipeline->>KV: Send wrapped DEK for unwrapping
    KV->>Pipeline: Unwrapped DEK (RSA private key never leaves KV)
    Pipeline->>Pipeline: Decrypt secret data with DEK (AES-GCM)
    Pipeline->>KV: Store plaintext as Key Vault secret
```

## Adding a New Secret

### 1. Build the tool

```sh
cd tooling/secret-sync
make
cd ../..
```

### 2. Get the public key (first time only per vault)

The public key is already embedded in `encryptedsecrets.yaml` under each vault's `keyEncryptionKey` field. You only need to download it if you're targeting a vault that doesn't have an entry yet. For a vault that already has an entry, `register` uses the embedded key and ignores `--public-key-file`.

```bash
KEYVAULT=arohcpdev-global  # adjust for target env
az keyvault key download --vault-name ${KEYVAULT} -n secretSyncKey -f ${KEYVAULT}-public-key.pem
```

For int/stg/prod (MSFT environments) you'll need PIM/JIT access first.

### 3. Prepare the secret content

#### Adding a new secret

Write the secret value to a file:

```sh
echo -n "my-secret-value" > /tmp/my-secret.txt
# OR for file-based secrets like a JSON pull secret:
cp ~/my-pull-secret.json /tmp/my-secret.txt
```

> [!IMPORTANT]
> Some secrets are expected to be base64-encoded before registration. Check what format the consuming service expects — look at existing secrets in the target Key Vault for reference.

#### Updating or appending to an existing secret

First, fetch the current value:

```sh
az keyvault secret show \
    --vault-name ${KEYVAULT} \
    --name ${SECRET_NAME} \
    --query value -o tsv > /tmp/my-secret.txt
```

If the secret is base64-encoded, decode before editing, then re-encode after:

```sh
# Decode
base64 -d < /tmp/my-secret.txt > /tmp/decoded-secret.txt

# ... edit /tmp/decoded-secret.txt ...

# Re-encode
base64 -i /tmp/decoded-secret.txt -o /tmp/my-secret.txt
```

### 4. Register the secret

Run once per target environment. The `--cloud` flag must match: `dev` for the dev vault, `public` for int/stg/prod.

```sh
# Dev
./tooling/secret-sync/secret-sync register \
    --cloud dev \
    --config-file dev-infrastructure/data/encryptedsecrets.yaml \
    --keyvault arohcpdev-global \
    --secret-file /tmp/my-secret.txt \
    --secret-name my-new-secret \
    --public-key-file arohcpdev-global-public-key.pem  # omit if vault already in yaml

# Int (public cloud)
./tooling/secret-sync/secret-sync register \
    --cloud public \
    --config-file dev-infrastructure/data/encryptedsecrets.yaml \
    --keyvault arohcpint-global \
    --secret-file /tmp/my-secret.txt \
    --secret-name my-new-secret
```

Repeat for each environment you need to target (`arohcpstg2-global`, `arohcpprod-global`).

The command is idempotent — re-running with the same secret name overwrites the encrypted value. This is also how rotation works.

> [!TIP]
> Clean up your plaintext secret file after use.

## Removing a Secret

Deleting an entry from `encryptedsecrets.yaml` only stops the `SecretSync` step from writing it. The copy already in each global Key Vault stays there until it is deleted. To remove a secret:

1. Delete its entry from every vault in `encryptedsecrets.yaml`, and its validator from [`tooling/secret-sync/decrypt_integration_test.go`](../tooling/secret-sync/decrypt_integration_test.go).
2. Add its name to `RETIRED_KEY_VAULT_SECRETS` (comma-separated, no spaces) on the `housekeeping` step in [`global-pipeline.yaml`](../dev-infrastructure/global-pipeline.yaml). During each environment's next Global rollout, [`global-housekeeping.sh`](../dev-infrastructure/scripts/global-housekeeping.sh) deletes the secret from that environment's global Key Vault. Names that are already gone are skipped, so they can stay in the list.

Key Vault soft-deletes the secret: it can be recovered until the vault's retention period ends, and `SecretSync` cannot write a secret with the same name until it is recovered or purged.

## Rotate the Public Key

> [!WARNING]
> Do not create a new version of `secretSyncKey` with the current tooling. The `SecretSync` step in that environment would fail for every secret wrapped with the previous key, and re-registering does not pick up the new public key.

Two behaviors of the vendored `secret-sync` tool (`populate/options.go` and `register/options.go` under `vendor/github.com/Azure/ARO-Tools/tools/secret-sync/`) make a key-encryption-key rotation unsafe today:

- `populate` unwraps each data encryption key with the latest version of `secretSyncKey`, because it passes an empty key version to the Key Vault `Decrypt` call. Once a new version exists, ciphertext wrapped with the previous public key no longer decrypts, and the step stops at the first secret that fails. Stage and Prod deploy the ciphertext of their pinned revision, so they keep the old ciphertext until their next promotion.
- `register` reads `--public-key-file` only when the vault has no `keyEncryptionKey` in `encryptedsecrets.yaml`. For a vault that already has an entry, re-registering still wraps with the old embedded public key, even when you pass the new one.

Rotating the key-encryption key also does not change who can read the secrets, because `populate` stores the plaintext as regular secrets in the same vault. To reduce the exposure of a credential, rotate the secret value at its issuer and [register the new value](#4-register-the-secret).

A safe key rotation needs version-aware decryption, a supported way to replace the embedded public key, and a migration plan for pinned environments. This is tracked in [AROSLSRE-2802](https://redhat.atlassian.net/browse/AROSLSRE-2802).

## Rotating the Component-Sync Pull Secret

> [!NOTE]
> The `component-sync-pull-secret` contains `registry.stage.redhat.io` credentials for pulling OADP/Velero images. The pull secret JSON is sourced from the [OADP QE automation repo](https://gitlab.cee.redhat.com/migrationqe/oadp-qe-automation/-/blob/main/operator/generic/pull-secrets.json).

The image-updater Prow job consumes a normalized Docker config copy from the `hcm-aro/component-sync-pull-secret/pull-secret` Google Secret Manager field. When rotating this pull secret, update that field with the decoded `config.json` value as part of the same operation; the job does not access the DEV Key Vault directly.

## Renewing the Prow Token

The `prow-token` secret authenticates EV2 pipeline requests to the OpenShift CI Gangway API for E2E gating tests. It is registered in all 4 global Key Vaults.

Instead of running `register` manually for each vault, use the dedicated renewal script which automates extraction and registration across all 4 vaults:

```bash
./dev-infrastructure/openshift-ci/renew-prow-token.sh --extract
```

You can also follow the [general registration steps above](#4-register-the-secret) to register the token manually one vault at a time.

For the full procedure (prerequisites, steps, what happens after merge), see the [Renew the Prow Token SOP](sops/renew-prow-token.md).

## Validating Encrypted Secrets

See [`tooling/secret-sync/README.md`](../tooling/secret-sync/README.md#validating-encrypted-secrets) for how to run `make test-decrypt` to validate encrypted secrets.
