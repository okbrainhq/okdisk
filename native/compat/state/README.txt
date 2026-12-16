native/compat/state/service - files exactly as okdiskd (Go, linux/cmd/okdiskd at 0ac8ad1) wrote them
into its --service-dir, kept byte for byte so native/tests/existing.sh can build an okdiskd layout
without Go (native-check never runs Go):

  .okdisk-service  okdiskd's service directory marker (app.go ServiceMarker)
  service.json     after PUT /api/listener and PUT /api/share (version 2, a share ACL rule)
  jobs.json        after a check and a cleanup plan job (ids 92efea7694c703d7, 3d4aa0fc7fa7f9b7)

Made on 2026-12-16 with fresh synthetic stores in a throwaway directory
(/tmp/okdisk-compat-golden, removed afterwards; its path appears inside the job results):
okdiskctl register, okdiskd --state S --service-dir D --admin-port 0, the requests above, SIGINT.
Test data only: the daemon reads these copies, never this directory.
