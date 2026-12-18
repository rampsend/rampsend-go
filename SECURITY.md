# Security policy

## Reporting a vulnerability

Please email **security@email.rampsend.com** and don't open a public issue, discussion or pull
request. Include the SDK (rampsend-go), its version, what you found and how to reproduce it.

We acknowledge reports within 2 business days, keep you updated while we fix the issue, and
credit you in the release notes if you'd like. Please give us a reasonable time to ship a fix
before you disclose anything publicly, and don't access, change or delete other people's data
while testing.

## Supported versions

Security fixes go into the newest release. Until 1.0, upgrade to the latest 0.x version to get
them.

## Keeping your API key safe

- Use the SDK on your server only. Never put a Rampsend API key in a browser, mobile app or
  public repository.
- Give each key only the scopes it needs, and revoke keys you no longer use from the Rampsend
  dashboard.
- The SDK only talks to `https://` endpoints, never follows redirects and keeps the key out of
  errors, logs and debug output. If you see a key in any output, report it as above.
