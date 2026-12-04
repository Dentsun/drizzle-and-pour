# Protobuf code generation (Buf, local plugins pinned in `make tools`).
.PHONY: gen

gen:
	buf generate
