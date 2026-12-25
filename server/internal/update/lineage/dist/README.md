Generated: the commits a build is made from (`go generate ./internal/runtimepkg`, which the Dockerfile and the deploy /
publish scripts run before building), so that a hub can tell whether its build contains the one a computer runs
(docs/operations/node-update.md "Which build is newer"). `head.json` is the commit and the release tags in it;
`commits.bin` the first five bytes of each commit id, sorted. Without them, as in this checkout, nothing is known and
every such update asks first. Only this README is committed.
