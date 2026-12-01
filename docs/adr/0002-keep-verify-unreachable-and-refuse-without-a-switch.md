# Keep Upstream's Verify Method Unreachable, and Refuse Without a Switch

Status: accepted
Date: 2026-11-30

The owner ruled that the proxy never sends a model request of its own. Upstream's login verification sends one. The fork removes its route and refuses the login's verify parameter, and keeps the method and its upstream tests, which upstream keeps growing: 4 test files of 2,577 lines in the 13 days to 2026-11-27. Deleting the method stops two upstream test packages from compiling at each rebase. The fork's refusals have no config switch: a profile without the key would send requests the proxy must never make.

Rejected: deleting the verify method -- each rebase would delete upstream's growing verify tests and resolve one more conflict in conductor_execution.go.
Rejected: one default-off config key for every refusal -- a profile that omits it sends model requests the proxy must never make.
