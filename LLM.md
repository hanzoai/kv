# Hanzo KV

The `deps` gitlink pins `hanzoai/kv-c` on Hanzo Factory. Update the C
libraries there, then advance the pin here. Managed checkouts must run
`git submodule update --init --recursive` before preparing the build
context. Make and CMake use the checked-out sources without fetching them.
