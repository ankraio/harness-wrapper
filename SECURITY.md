# Security policy

## Reporting a vulnerability

Please report vulnerabilities privately through GitHub's
[private vulnerability reporting](https://github.com/ankraio/harness-wrapper/security/advisories/new). Include the version, a description and, if you can, steps to reproduce. We acknowledge reports
within three working days and keep you informed until a fix is released.

Please do not open public issues for security problems.

## Supported versions

Security fixes are made for the latest minor release.

## Scope

In scope: authentication bypass, a way to make a harness run its own tools (commands, file writes, web access)
through the API, leaking credentials or other requests' data, and denial of service that the documented limits do
not contain. The threat model is described in the README's "Security model" section.
