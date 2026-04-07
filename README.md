# provider-service

Adapter untuk Xendit, Midtrans, dan DOKU, circuit breaker, urutan provider, dan kredensial.

Repository ini adalah bagian dari Payment Orchestration Gateway dan dipasang sebagai submodule di [payment-platform](https://github.com/shoelfikar/payment-platform), yang memuat cara menjalankan seluruh sistem.

> Service ini sedang dibangun. Yang sudah ada adalah QRIS dan virtual account BCA di Xendit: membuat pembayaran dan mencarinya lewat `reference_id`. Provider dan metode lain belum didukung.

Server gRPC memakai mTLS dan hanya menerima `payment-service`. `TLS_DIR` harus menunjuk ke folder berisi `tls.crt`, `tls.key`, dan `ca.crt`.

`XENDIT_SECRET_KEY` wajib berisi key mode test, yang berawalan `xnd_development_`. Service menolak berjalan dengan key lain.

Kedaluwarsa kode QR dan nomor VA mengikuti `expires_at` dari `payment-service`. Xendit mengganti nama penerima di VA dengan nama akunnya di sandbox.

Permintaan create ke provider dikirim tepat satu kali. Hasil yang tidak jelas, misalnya timeout atau 5xx, dijawab `OUTCOME_AMBIGUOUS` supaya pemanggil mencari transaksinya dulu.

`DATABASE_URL` harus menunjuk ke database `payment_provider` dengan user bernama sama. Saat mulai, service menjalankan berkas baru di `migrations/`. Database dan user-nya dibuat oleh `make databases` di payment-platform.

`OTEL_EXPORTER_OTLP_ENDPOINT` adalah alamat penerima trace, misalnya `http://jaeger:4317`. Jika kosong, trace tidak dikirim, tetapi log tetap memuat `trace_id`.

```bash
make test
make lint
make vuln
docker build -t provider-service .
```
