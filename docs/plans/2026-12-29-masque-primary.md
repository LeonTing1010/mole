# Independent CONNECT-IP on an existing dual-stack node

The installed baseline is 3ba3870. Hybrid uses CONNECT-IP for eligible UDP and IPv6, with a separate stream selector on HY2 or REALITY. The WeChat fix, domestic and custom decisions, QUIC policy and physical IPv6 guard must survive either mode.

## Implementation and rollback

1. Add a verified per-deployment primary preference for adaptive starts. Keep existing empty markers hybrid. Primary builds a single proxy selector over REALITY and CONNECT-IP, initially on REALITY. Omit HY2 startup probes, outbound, rate control, web split and tuning. Preserve manual leg overrides. Validate config and pin tests with isolated HOME and disposable identities. Switching modes takes effect on a normal start. Disabling CONNECT-IP retires it immediately.
2. Keep remote DNS on the proxy selector. Preserve fixed independent checks, direct and blocked rules and pre-sniff IPv6 fallback. Check both HTTPS exit identities, both full-size UDP echoes and the selected route. Admit only the current engine/link. A miss, stale proof or lost health must return to REALITY with readback. A broken beta must permit a stable REALITY-only launch. Test missing registration, stale results, selector failures, restarts and fallback.
3. Run focused regressions, native engine checks, gofmt, diff checks, vet and scripts/verify-performance.sh. Keep the verified binary and the previous executable outside Git. Verify signing, hashes, running PIDs and preferences. Restore the prior executable on installation failure. Leave the live tunnel alone.

## Deployment decision fixed before measurement

Use isolated, interface-bound, loopback-only clients on the same Mac, node, engine, address family and HTTPS test endpoints. Compare direct CONNECT-IP against HY2 native upload at the active 20 Mbps rung and configured 200 Mbps limit. Rotate the order across six matched rounds, alternate directions and measure fresh HTTPS first byte at idle and during actual transfers. Record cold vs warmed tunnels, full completion time, exact request sizes and failures. Keep application data out. Stop on rate limits, reserve bytes before starting tests and stay within the additional 256 MiB synthetic allowance including checks. Never change the live selector or VPS.

Only propose primary by default after complete functional checks and at least four complete matched rounds. Require a median goodput gain of at least 10% in one direction against both HY2 references with a majority of paired wins, no more than 10% median loss in the other direction, no additional failures and no material idle or loaded first-byte regression (greater of 20 ms and 10% against current HY2). Incomplete or inconclusive evidence keeps hybrid. Report the scope and missing observations. No live reconnect or full TUN claim from sidecar measurements.
