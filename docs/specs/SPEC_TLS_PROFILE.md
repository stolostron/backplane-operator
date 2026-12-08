# TLS Profile Integration Specification

## Purpose and ownership

This specification describes how backplane-operator applies the OpenShift
APIServer TLS security profile to its webhook and publishes TLS settings for
Open Cluster Management consumers.

## Sources and entry points

- `main.go: main` reads the effective TLS profile at startup and configures the
  webhook server.
- `pkg/utils/utils.go: GetAPIServerTLSProfile` resolves predefined/custom
  profiles and gates their groups on OpenShift feature status.
- `pkg/utils/utils.go: tlsGroupPreferencesEnabled` matches the gate status to
  `ClusterVersion.status.history[0].version`.
- `pkg/utils/utils.go: WebhookTLSConfigOption` and `ConvertTLSGroups` configure
  the webhook's Go `tls.Config`.
- `pkg/rendering/renderer.go: EnsureTLSProfileConfigMaps` and
  `buildTLSProfileConfigMapData` publish the profile to `ocm-tls-profile`.

## Runtime behavior

### Profile and gate selection

The operator uses `APIServer/cluster.spec.tlsSecurityProfile`. An unset or
unrecognized profile resolves to Intermediate. Custom profiles use their inline
TLS settings. Group preferences are used only when the FeatureGate status entry
for the current ClusterVersion history version explicitly lists
`TLSGroupPreferences` as enabled.

| Profile / gate condition | Webhook groups | ConfigMap `groups` |
|---|---|---|
| Gate enabled, predefined profile selected | Selected profile groups | Original comma-separated IANA names |
| Gate enabled, custom groups configured | Configured custom groups | Original comma-separated IANA names |
| Gate enabled, no profile selected | Intermediate profile groups | Intermediate profile group names |
| Custom profile omits groups | Go defaults | Empty string |
| Gate disabled | Go defaults | Empty string |
| Gate status unknown, unreadable, or missing a matching version | Go defaults; log the reason | Empty string |
| APIServer profile unreadable | Existing TLS 1.2/cipher fallback and Go defaults | Same fallback and empty string |

Unknown or unreadable gate status does not discard the profile's minimum TLS
version or cipher suites. The APIServer profile read failure retains the
existing TLS 1.2/cipher fallback. Non-OpenShift and unit-test profile resolution
uses Intermediate TLS version/ciphers with Go's default groups.

### Webhook group configuration

OpenShift groups map to Go `tls.CurveID` values. Go controls preference order;
the configured list acts as the allowed set. Unsupported entries are logged
and skipped when at least one supported group remains. An explicit list with no
usable groups fails startup rather than silently widening to Go defaults.

In FIPS mode, plain X25519 is excluded by Go's FIPS TLS policy, and
X25519MLKEM768 is excluded by the OpenShift TLS profile contract. Other groups
are retained according to the supported profile mapping and Go's FIPS TLS
policy.

When groups are omitted or not enabled, `CurvePreferences` remains unset so Go
chooses its defaults. The webhook resolves its profile and gate status at
startup; profile or gate changes take effect after the existing operator
rollout/restart behavior.

### ConfigMap publishing and consumer contract

`EnsureTLSProfileConfigMaps` writes `minTLSVersion`, `cipherSuites`, and
`groups` to `ocm-tls-profile`. The group value contains original IANA names,
not the webhook's FIPS-filtered subset, allowing consumers to apply their own
runtime policy. An empty group list is written as `groups: ""`.

The repository pins `open-cluster-management.io/sdk-go v1.4.0`. Its current TLS
ConfigMap parser reads only the minimum TLS version and cipher-suite keys; it
does not parse or apply `groups`. Therefore, this operator publishes the group
contract, but existing consumers using that parser will not enforce non-empty
group preferences until SDK consumer support is available.

## Failure handling

- APIServer read failures are logged. The webhook and ConfigMap use the
  existing TLS 1.2/cipher fallback with groups unset.
- ClusterVersion or FeatureGate read failures, absent version matches, and
  conflicting/unspecified gate status are logged and treated as unknown; group
  preferences are omitted while profile TLS version/ciphers are retained.
- A configured group list that converts to no usable webhook groups returns an
  error and prevents webhook startup.
- ConfigMap cipher conversion errors are returned to reconciliation.

## Acceptance checks

- Unit tests cover predefined/custom profile selection, enabled/disabled/
  unknown gate states, fallback behavior, FIPS filtering, and ConfigMap updates.
- TLS handshake tests verify that a shared configured group succeeds and
  disjoint configured groups fail negotiation.
- On a non-production cluster with `TLSGroupPreferences` enabled, verify the
  APIServer profile, matching FeatureGate status version, resulting webhook
  configuration, and ConfigMap contents. Recheck that the operator rollout
  restarts the webhook after profile changes.
