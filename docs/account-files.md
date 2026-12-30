# Unattended camera login

One Rosetta Cam container can sign in at startup using a read-only file per camera account. Use the same [Rosetta YAML](../examples/file-login/rosetta.yaml) for Docker, Compose, Kubernetes or a local process. The account worker reads the file when it starts. No initial CLI command, helper container or Kubernetes API access is required when the provider accepts the login.

**Eufy is the first adapter with file login.** A provider can require human verification. See [recovery](#recovery-and-rotation) before deploying an unattended site.

## Account files

Each account lives under `adapters.<platform>.accounts.<name>`. This example connects the Eufy account `home` to the camera alias `yard`.

```yaml
adapters:
  eufy:
    accounts:
      home:
        country: US
        stateDir: /data/home
        encryptionKeyFile: /run/secrets/eufy.key
        credentialsFile: /run/secrets/home.credentials.json
cameras:
  yard:
    type: eufy
    account: home
    device: yard
    liveVideo: true
```

Mount the following files. Keep them outside your checkout and restrict access to the service user. All paths can also be relative to the YAML file.

| File | Contents |
| --- | --- |
| `home.credentials.json` | UTF-8 JSON, at most 64 KiB. The adapter defines the fields inside `credentials`. Each `devices` key is a YAML `device` alias and each value is a unique vendor device ID. |
| `eufy.key` | Exactly 32 random **binary** bytes. Preserve this key across upgrades and back it up separately from the state volume. |
| `yard.password` | An independent password for the virtual camera's ONVIF and RTSP clients. The NVR never uses the vendor password. |

For Eufy, put the account email and password in `credentials`. Use the exact **camera serial number** from the Eufy app for each device ID. A HomeBase serial, camera name or position in a device list cannot select a camera.

```json
{
  "credentials": {
    "email": "camera-account@example.org",
    "password": "REPLACE_WITH_ACCOUNT_PASSWORD"
  },
  "devices": {
    "yard": "REPLACE_WITH_CAMERA_SERIAL"
  }
}
```

For a second camera on this account, add its alias and serial to the same `devices` object and a corresponding camera in YAML. Map exactly the aliases configured for the account. Other cameras in the vendor inventory can stay unassigned. Give each additional account its own files and state directory. Omit `credentialsFile` on any account that should use [interactive pairing](eufy.md#pair-in-docker).

## Docker CLI

From this checkout, choose a private LAN address reachable by the NVR and prepare a new directory as a non-root user. These commands refuse to overwrite existing files. **Do not regenerate an existing encryption key.** Set the country and camera options in the copied YAML.

```sh
export RC_IP=192.0.2.10
export RC_DIR="$HOME/.config/rosetta-cam"
export RC_USER="$(id -u):$(id -g)"
umask 077
mkdir -p "$RC_DIR/data" "$RC_DIR/secrets"
(set -C
  sed "s/192\\.0\\.2\\.10/$RC_IP/" examples/file-login/rosetta.yaml > "$RC_DIR/rosetta.yaml" &&
  openssl rand 32 > "$RC_DIR/secrets/eufy.key" &&
  openssl rand -hex 16 > "$RC_DIR/secrets/yard.password"
)
```

Use a private editor or secret manager to create `$RC_DIR/secrets/home.credentials.json` using the format above. Keep passwords out of command arguments, environment variables and shell history. Choose **one** of the launch methods below.

```sh
docker run -d --name rosetta-cam --read-only \
  --user "$RC_USER" --cap-drop ALL --security-opt no-new-privileges \
  -e ROSETTA_CAM_CONFIG=/config/rosetta.yaml \
  -v "$RC_DIR/rosetta.yaml:/config/rosetta.yaml:ro" \
  -v "$RC_DIR/secrets:/run/secrets:ro" -v "$RC_DIR/data:/data" \
  -p "$RC_IP:8081:8081/tcp" -p "$RC_IP:8555:8555/tcp" \
  ghcr.io/andrewmunsell/rosetta-cam:latest run
docker logs --tail 20 rosetta-cam
```

## Compose and other runtimes

With the same directory and exported variables, run the [Compose example](../examples/file-login/compose.yaml).

```sh
docker compose -f examples/file-login/compose.yaml up -d
docker compose -f examples/file-login/compose.yaml logs --tail 20
```

For other runtimes, run `/rosetta run` with `ROSETTA_CAM_CONFIG` pointing to the YAML. Map the config and secrets read-only and make `/data` persistent and writable. For a native installation with the adapter dependencies, adjust paths in the YAML to local files and run `rosetta run -config /path/to/rosetta.yaml`.

## Kubernetes and GitOps

Copy [examples/file-login](../examples/file-login) into your deployment repository. The [Kustomization](../examples/file-login/kustomization.yaml) generates a ConfigMap from the same YAML. The [workload](../examples/file-login/kubernetes.yaml) runs one replica with a Recreate strategy and a persistent volume for the encrypted session.

1. Set `advertisedHost` to an IPv4 address reachable from the NVR. The sample uses an internal ClusterIP Service. For a recorder outside the cluster, provide private routing or an internal load balancer for TCP 8081 and 8555. Restrict both ports to trusted clients because ONVIF HTTP and RTSP are unencrypted.
2. Have your secret manager supply a [Kubernetes Secret](https://kubernetes.io/docs/concepts/configuration/secret/) named `rosetta-secrets` in the same namespace. Provide three keys named exactly as in the table above. Mount the decoded binary encryption key without an extra base64 layer or newline. Keep the Secret values out of Git.
3. Use storage that supports SQLite locking and gives UID 10001 write access. The private database must stay mode 0600. The example sets [fsGroupChangePolicy](https://kubernetes.io/docs/tasks/configure-pod-container/security-context/#configure-volume-permission-and-ownership-change-policy-for-pods) to `OnRootMismatch`. Verify the behavior of your volume driver on remount.
4. Pin the [image version or digest](delivery.md#container-publishing) for reproducible rollouts. Preview with `kubectl kustomize examples/file-login`, then sync the directory with your GitOps controller. When changing a Secret, roll the Pod after the updated files are available.

## Recovery and rotation

- **First start.** Rosetta checks the file, authenticates, verifies the requested camera IDs against Eufy's cloud inventory and saves the complete binding in encrypted SQLite. The email, device IDs and session are encrypted there. The account password stays out of the database. `rosetta validate` checks YAML references without opening the credentials file or contacting the provider.
- **Restart.** A matching account email and alias map reuse the saved session. A changed password takes effect at the next login. A changed email or alias map triggers a fresh login and inventory check at worker startup. Sessions created before file login was introduced lack an email binding, so adding the file causes one fresh login. The file must remain readable while configured. To switch to saved-session-only operation, remove the setting and mount together and restart.
- **Expired session.** During push startup, the worker can make one fresh login for an expired saved token. It stops on a repeated rejection, vendor hold-off, push credential rejection or challenge. It does not continuously watch the file or retry passwords on a timer.
- **Login failure.** Check the file mount, country, camera access and outbound connectivity. An unreadable file, invalid mapping or failed login leaves the prior saved binding intact and the affected camera unavailable. Correct the issue and restart. A running container alone does not establish successful pairing. [Verify push and video](eufy.md#verify-the-connection).
- **CAPTCHA or two-factor verification.** When the worker reports that interactive verification is required, run `docker exec -it rosetta-cam /rosetta pair eufy home`, `docker compose -f examples/file-login/compose.yaml exec rosetta /rosetta pair eufy home` or `kubectl exec -it deploy/rosetta-cam -- /rosetta pair eufy home`. Use the same email and select the cameras matching the file. Restart the container or roll the Pod. Codes are entered at the terminal only. If verification is mandatory on every new login, a fully unattended first login is unavailable for that account.
