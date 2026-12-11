# Vicar Armorial

Build the HA status service with Go 1.26 and a C compiler.

```sh
go build -o vicar-ha ./cmd/vicar-ha
./vicar-ha config/ha.example.json
```

Package the Armorial WebUI extension from the repository root.

```sh
tar -czf vicar-sdk.tar.gz manifest.json src
```

[Deployment and usage](https://wiki.mcnb.dev/deploy/vicar) · [Vicar API](https://github.com/CoreMatch/MC-Contract/blob/main/docs/api/openapi/vicar-v1.yaml)
