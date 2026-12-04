# Vulnerability reachability report

Source: https://github.com/OWASP/NodeGoat at commit c5cb68a7084e4ae7dcc60e6a98768720a81841e8. Coverage: partial.

## Summary

| Severity | Package and version | Scope | Direct | Verdict |
|---|---|---|---|---|
| CRITICAL | marked 0.3.5 | runtime | yes | reachable-mitigated |
| HIGH | body-parser 1.18.3 | runtime | yes | reachable |
| HIGH | express 4.16.4 | runtime | yes | reachable |
| HIGH | mongodb 2.2.36 | runtime | yes | unknown |
| HIGH | swig 1.4.2 | runtime | yes | reachable |
| HIGH | underscore 1.9.1 | runtime | yes | not-used |
| HIGH | grunt 1.0.3 | development | yes | not-used |
| HIGH | async 2.6.1 | development | yes | not-used |
| HIGH | minimist 0.0.8 | runtime | no | unknown |
| MODERATE | qs 6.5.2 | runtime | no | reachable |
| MODERATE | lodash 4.17.11 | development | no | not-used |

## Active findings

### F-001: marked, GHSA-rrrm-qjm4-v8hf

The package is loaded at server.js:13 and given to every view at server.js:129.
The memo page calls it on what a signed-in person saved, app/views/memos.html:31,
with the sanitize option set at server.js:126.
