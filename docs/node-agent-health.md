# Node health worker (BRI-756)

`brimble node install` keeps its existing saved identity and outbound TLS NodeAgent connection. After registration it starts lightweight heartbeats before WireGuard join and installation; normal cadence is fifteen seconds with five-second RPC deadlines. A separate serial sampler has a ten-second deadline and a three-second host-probe budget. Slow local probes and assignment work do not block liveness.

Health adds optional memory, bytes/inodes for three fixed data paths, NTP synchronized state and role-specific systemd service state. Unknown is distinct from zero, false or Ready=False. Unsupported inode accounting does not discard valid byte capacity. Only one pending sample is retained; each is sent once and expires after thirty seconds. Missing readiness stays `readiness_unknown`, rather than fabricating a negative observation.

Transient heartbeat, assignment retrieval and registration failures use bounded exponential jitter; gRPC reconnect is capped at thirty seconds. A successful response resets its loop's retry delay. Existing running-assignment ownership reports keep their lease cadence. Steady-state credential/configuration refusal stops the worker without automatic re-enrollment. Existing systemd restart behavior remains. Initial registration retains its existing bounded authentication retry window during the Core/Heracle machine handoff.

Deploy matching Heracle protocol support before this CLI, then compatible Core responses and aligned monitoring thresholds. Heracle owns server-clock receipt times and monitoring; see its `docs/node-agent-health.md` and `deploy/cluster-service/alerts.nodes.yml`. A fresh heartbeat cannot refresh an old sampled-health timestamp. Node health is independent of optional customer telemetry and the public HAProxy Kubernetes API endpoint.

Source only: tests/builds/typechecks/lint are paused, the new CLI has not been released or deployed, and Linux outage/recovery acceptance remains. Credential-isolation/revocation auditing, supervised fleet updates/rollback and agent/baseline version reporting remain subsequent BRI-756 work.
