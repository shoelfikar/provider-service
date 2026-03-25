# provider-service

Adapter untuk Xendit, Midtrans, dan DOKU, circuit breaker, urutan provider, dan kredensial.

Repository ini adalah bagian dari Payment Orchestration Gateway dan dipasang sebagai submodule di [payment-platform](https://github.com/shoelfikar/payment-platform), yang memuat cara menjalankan seluruh sistem.

> Service ini baru berisi kerangka. Yang sudah ada adalah `GET /healthz` di port 8080 dan server gRPC di port 9090. Method gRPC-nya masih menjawab `Unimplemented`.

Server gRPC memakai mTLS dan hanya menerima `payment-service`. `TLS_DIR` harus menunjuk ke folder berisi `tls.crt`, `tls.key`, dan `ca.crt`.

Nanti terhubung ke: API provider.

```bash
make test
make lint
make vuln
docker build -t provider-service .
```
