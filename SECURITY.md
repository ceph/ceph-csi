# Security Policy

## Supported Versions

Security fixes are applied to the currently supported Ceph-CSI releases.
The supported window of Ceph-CSI versions is `N.(x-1)` (where `N` is the
latest major release and `x` is the latest minor release). For the list
of releases and tested versions, please refer to the
[Ceph-CSI releases](https://github.com/ceph/ceph-csi/releases).

## Reporting a Vulnerability

**Please do not report security vulnerabilities through public GitHub issues,
discussions, or pull requests.**

Instead, please report them privately by opening a
[GitHub security advisory](https://github.com/ceph/ceph-csi/security/advisories/new)
for this repository.

Please include as much of the following information as possible to help
maintainers triage the report:

- The type of issue (for example privilege escalation, information disclosure,
  or denial of service)
- The affected component and Ceph-CSI version or commit
- Step-by-step instructions to reproduce the issue (or a reproducer)
- Proof-of-concept, exploit code, or a suggested fix, if available
- The impact of the issue, including how an attacker might exploit it
- To whom credit should be given (and with what affiliations), or whether you
  prefer to remain anonymous
- Any disclosure timeline or embargo requirements you have in mind

## Disclosure Process

1. Maintainers review the private security advisory and confirm the affected
   versions.
1. A fix is prepared and reviewed privately in the advisory, and a release
   (with backports to supported branches where applicable) is prepared.
1. Once the release containing the fix is available, the security advisory
   (and CVE, where applicable) is published. Credit is given to the reporter
   unless they prefer to remain anonymous.

We ask reporters to follow coordinated disclosure and allow up to 90 days from
the initial report for a fix to be released before any public disclosure. Thank
you for helping keep Ceph-CSI and its users secure.
