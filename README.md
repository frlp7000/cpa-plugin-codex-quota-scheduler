# Codex Auto Recovery

[简体中文](README.zh-CN.md) | English | [Changelog](CHANGELOG.md)

v0.5.0 narrows the original quota scheduler to account pause and recovery. **CPA selects accounts. This plugin never polls quotas or sends test requests.**

## Behavior

- An explicit Codex `429 usage_limit_reached` with a valid future upstream reset deadline pauses the account by setting `disabled: true`.
- At that deadline, the account is re-enabled and marked **awaiting a normal request**. A successful normal request confirms recovery. Renewed exhaustion with a valid deadline pauses it again.
- Missing or expired deadlines delegate to CPA without guessing a cooldown or writing the auth file.
- Ordinary rate limits, timeouts, server errors, and authentication failures remain CPA's responsibility.
- The plugin never adopts pre-existing manual disables. Credential changes stop automatic writes and require operator review.

Free and Plus accounts use their actual upstream deadlines. Recovery runs in the background, including while the page is closed. Only the auth file's `disabled` field is changed. After enabling, clearing the credential's core cooldown is best effort.

## Installation

Add this custom source in CPA's Plugin Store and select **Codex Auto Recovery (frlp)** version **0.5.0**:

```text
https://raw.githubusercontent.com/frlp7000/cpa-plugin-codex-quota-scheduler/fix/quota-recovery-and-routing/registry.json
```

[GitHub Releases](https://github.com/frlp7000/cpa-plugin-codex-quota-scheduler/releases/latest) provides Linux/amd64 and Windows/amd64 ZIP packages and `checksums.txt`. Select the platform of the **CPA server**. For manual installation, extract the `.so` or `.dll` to the matching plugin directory, such as `plugins/linux/amd64/`, then restart CPA.

The plugin ID remains `codex-quota-scheduler` for upgrades. Replace the original library; do not load both variants simultaneously.

```yaml
plugins:
  enabled: true
  configs:
    codex-quota-scheduler:
      enabled: true
      priority: 1
```

Account priorities, weights and routing strategies stay in CPA. The plugin's page exposes only:

```yaml
enable_managed_quota_disable: true
max_log_entries: 200
log_retention: 24h
lifecycle_event_limit: 50
```

Turning off new pauses still allows existing owned pauses to resume on schedule.

## Interface and state

Accounts, Event log and Settings use top tabs instead of a second sidebar. Accounts show pause deadlines and countdowns, and distinguish re-enabled accounts from confirmed recovery. Refreshing status reads only CPA metadata and local recovery records.

Management authorization is retained. CPA's current iframe does not forward its session, so a compact connection dialog remains; previously remembered plugin keys can be reused. Keys are sent only to the current CPA origin and are not stored by default.

State lives in the system user configuration directory at `CLIProxyAPI/codex-quota-scheduler/recovery.json`. Upgrade imports necessary v0.4.x configuration and managed ownership records without changing old files. Missing legacy deadlines require manual attention. Restarts preserve deadlines and credential fingerprints.

State contains account identifiers, timestamps, credential hashes and logs, never access tokens, refresh tokens or management keys.

## Development

Go 1.26, CGO and a C compiler are required.

```bash
make test
make vet
make package VERSION=0.5.0
DUMP_PAGE_SCRIPT=/tmp/recovery-page.js go test -run TestDumpPageScript .
node --check /tmp/recovery-page.js
CC=x86_64-w64-mingw32-gcc make package VERSION=0.5.0 GOOS=windows GOARCH=amd64
```

This fork is based on [JefferyZhang2019/cpa-plugin-codex-quota-scheduler](https://github.com/JefferyZhang2019/cpa-plugin-codex-quota-scheduler). It reuses the ABI, auth parsing, credential fingerprint format and platform-specific atomic replacement logic. See [LICENSE](LICENSE) for the MIT license.
