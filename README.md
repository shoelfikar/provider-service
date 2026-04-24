# provider-service

Adapter untuk Xendit, Midtrans, dan DOKU, circuit breaker, urutan provider, dan kredensial.

Repository ini adalah bagian dari Payment Orchestration Gateway dan dipasang sebagai submodule di [payment-platform](https://github.com/shoelfikar/payment-platform), yang memuat cara menjalankan seluruh sistem.

> Service ini sedang dibangun. Yang sudah ada adalah QRIS, virtual account BCA, OVO, DANA, dan ShopeePay di Xendit: membuat pembayaran dan mencarinya lewat `reference_id`, serta refund untuk QRIS, DANA, dan ShopeePay. Di Midtrans, metode dan refund yang didukung sama. Di DOKU, yang sudah ada adalah membuat dan mencari pembayaran QRIS, VA BCA, OVO, DANA, dan ShopeePay, serta refund untuk DANA dan ShopeePay. QRIS di DOKU belum diuji.

Server gRPC memakai mTLS dan hanya menerima `payment-service`. `TLS_DIR` harus menunjuk ke folder berisi `tls.crt`, `tls.key`, dan `ca.crt`.

`XENDIT_SECRET_KEY` wajib berisi key mode test, yang berawalan `xnd_development_`. Service menolak berjalan dengan key lain. `MIDTRANS_SECRET_KEY` boleh kosong, tetapi jika diisi harus berawalan `SB-Mid-server-`.

`PROVIDERS_QRIS`, `PROVIDERS_VA`, `PROVIDERS_OVO`, `PROVIDERS_DANA`, dan `PROVIDERS_SHOPEEPAY` mengatur urutan provider tiap metode, misalnya `doku,xendit`. Tanpa variabel itu, metodenya hanya memakai Xendit. Provider tanpa kredensial, atau yang belum mendukung metodenya, dilewati dan dicatat di log saat service mulai. Urutan hanya berlaku untuk percobaan baru. Percobaan lama tetap di provider-nya, jadi jangan hapus kredensial sebuah provider selama masih ada pembayaran yang berjalan di sana.

Kedaluwarsa kode QR dan nomor VA mengikuti `expires_at` dari `payment-service`. Xendit mengganti nama penerima di VA dengan nama akunnya di sandbox.

Masa tautan DANA dan ShopeePay tidak bisa diatur, dan Xendit tidak menyebutnya dalam jawabannya. Service ini menghitung 30 menit dari waktu pembuatan, sesuai hasil uji di sandbox. [Dokumentasi DANA](https://docs.xendit.co/docs/dana) menyebut 24 jam, jadi periksa lagi sebelum memakai kunci produksi. Tautan yang tidak dipakai berstatus `FAILED` tanpa kode di Xendit, dan dilaporkan sebagai `EXPIRED`. Di sandbox, tautan DANA masih bisa dibayar sesudahnya, lalu statusnya menjadi `SUCCEEDED`.

OVO meminta persetujuan lewat ponsel pelanggan, jadi jawabannya tidak memuat instruksi. `customer_phone` harus berawalan `+62`. Masa bayarnya 15 menit menurut [dokumentasi OVO](https://docs.xendit.co/docs/ovo) dan tidak bisa diatur. Angka itu belum terukur, karena sandbox langsung melunasi semua pembayaran OVO.

Midtrans hanya bisa dipanggil di alamat sandbox-nya. Penolakannya sering datang dengan HTTP 200, jadi kode yang dipakai adalah `status_code` di dalam isinya. Kode 202 dan 406 dijawab `OUTCOME_AMBIGUOUS`, karena transaksinya mungkin sudah ada. Pencarian QRIS di Midtrans tidak memuat kode QR. QRIS lewat Midtrans belum diuji sampai lunas, karena simulatornya menolak pembayaran.

OVO, DANA, dan ShopeePay lewat Midtrans dibuat dari dokumentasi dan **belum diuji** sampai lunas, karena metodenya belum aktif di akun sandbox kami. Yang sudah terbukti di sandbox hanya penolakannya: 402 untuk OVO dan ShopeePay, dan 401 untuk DANA. Masa bayar [OVO](https://docs.midtrans.com/reference/ewallet-ovo) selalu 65 detik.

DANA di Midtrans hanya tersedia lewat [BI-SNAP](https://docs.midtrans.com/reference/direct-debit-api-gopay), yang punya alamat dan kredensial sendiri: `MIDTRANS_BI_SNAP_CLIENT_ID`, `MIDTRANS_BI_SNAP_CLIENT_SECRET`, `MIDTRANS_BI_SNAP_PARTNER_ID`, dan `MIDTRANS_PRIVATE_KEY`. Isi semuanya atau kosongkan semuanya. Tanpa kredensial itu, DANA tidak pernah dikirim ke Midtrans. Private key ditulis sebagai PKCS #8 dalam satu baris base64, tanpa baris awal dan akhir PEM. Kredensial BI-SNAP tidak menunjukkan apakah ia live atau sandbox, jadi alamat sandbox ditulis tetap di kode. Notifikasi BI-SNAP belum diterima, sehingga pembayaran DANA hanya diketahui lunas lewat pencarian.

DOKU memakai [SNAP](https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/e-wallet/dana.md) untuk VA, DANA, dan ShopeePay, dengan `DOKU_CLIENT_ID`, `DOKU_SECRET_KEY`, dan `DOKU_PRIVATE_KEY`. Isi ketiganya atau kosongkan ketiganya. Kredensialnya tidak menunjukkan apakah ia live atau sandbox, jadi alamat sandbox ditulis tetap di kode. Kecuali untuk QRIS, ID transaksi di DOKU adalah `X-EXTERNAL-ID` yang kami kirim, yaitu `provider_key`. Kode 409, dan 404 dengan kode `4042718`, dijawab `OUTCOME_AMBIGUOUS`, karena `reference_id` itu sudah punya pembayaran. Sandbox DOKU menolak DANA dan ShopeePay sebesar tepat Rp20.000.000.

Status DANA dan ShopeePay di sandbox DOKU tidak selalu benar. Setelah batas waktunya lewat, sandbox bisa menyatakan pembayaran yang tidak dibayar sebagai `SUCCESS`, di kedua API status dan di webhook. Karena itu service ini juga membaca `service_code` di [API status non-SNAP](https://docs.doku.com/developers/get-started-with-doku-api/check-status-api/non-snap.md). Kode 56 dan 58 dihitung lunas. Kode 55 muncul untuk pembayaran yang tidak dibayar, tetapi juga untuk dua pembayaran yang dibayar lewat tautan ganda, jadi kode itu tidak dihitung lunas dan hanya dicatat di log. Akibatnya, uang yang baru diketahui DOKU lewat kode 55 tidak melunasi pesanan dan harus diperiksa manual. Arti kode itu disimpulkan dari 21 pembayaran di sandbox, bukan dari dokumentasi, jadi tanyakan ke DOKU sebelum memakai kunci produksi.

OVO di DOKU memakai [API non-SNAP](https://docs.doku.com/developers/accept-payments/direct-api/non-snap/e-wallet/ovo-push-payment.md). Jawabannya baru datang setelah pelanggan bertindak di aplikasi OVO, atau setelah sekitar 70 detik, jadi create menunggu sampai 90 detik. Hasilnya dibaca dari `ovo_payment.response_code`, karena DOKU menulis `FAILED` juga saat OVO tidak menjawab. Kode 00 berarti lunas. Kode 13, 14, 17, 56, 58, 61, 63, 64, 65, dan 67 berarti ditolak. Kode 68, status `TIMEOUT`, dan kode lain berarti tidak diketahui. Dari kode penolakan, hanya 14 dan 61 yang sudah diuji. Sandbox menolak OVO di atas Rp10.000.000 dengan kode 61. ID transaksinya adalah `reference_id`, karena DOKU tidak memberi ID unik untuk OVO.

QRIS di DOKU dibuat dari [dokumentasi QRIS](https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/qris.md) dan **belum diuji**. Isi `DOKU_QRIS_MERCHANT_ID` dan `DOKU_QRIS_TERMINAL_ID` keduanya, atau kosongkan keduanya. Tanpa kedua ID itu, QRIS tidak pernah dikirim ke DOKU. ID transaksinya adalah `referenceNo` dari DOKU, dan pencarian membutuhkan ID itu. Karena itu, pembayaran yang jawaban create-nya hilang tidak bisa dicari. Di sandbox, yang pernah terlihat hanya penolakan 404 dengan kode `4044708` saat kedua ID kosong. Dokumentasi DOKU saling bertentangan soal sandbox: [halaman API QRIS](https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/qris.md) menautkan simulator sandbox, sedangkan [halaman aktivasi QRIS](https://docs.doku.com/get-started/manage-business/manage-payment-methods/qris.md) menyebut sandbox tidak punya QRIS. Notifikasi QRIS memakai format lain yang belum diterima, jadi pembayaran hanya diketahui lunas lewat pencarian.

Permintaan create ke provider dikirim tepat satu kali. Hasil yang tidak jelas, misalnya timeout atau 5xx, dijawab `OUTCOME_AMBIGUOUS` supaya pemanggil mencari transaksinya dulu.

Refund juga dikirim tepat satu kali. Penolakan `REFUND_IN_PROGRESS` dan `INELIGIBLE_TRANSACTION` dijawab `OUTCOME_AMBIGUOUS`, karena Xendit memakainya juga saat refund lain masih berjalan. Refund membutuhkan ID pembayaran berawalan `py-`, yang diambil dari permintaan pembayarannya. ID itu bisa belum ada sesaat setelah pembayaran lunas. [Xendit](https://docs.xendit.co/apidocs/create-refund) tidak mendukung refund untuk VA dan OVO sekali bayar.

Refund QRIS, DANA, dan ShopeePay di Midtrans memakai [`/v2/{id}/refund`](https://docs.midtrans.com/reference/refund-transaction), dengan `reference_id` refund sebagai `refund_key`. Refund yang jawabannya hilang dicari di `refunds` pada API status. Midtrans hanya mencatat refund yang sudah disetujuinya, jadi refund di daftar itu dilaporkan sebagai `SUCCEEDED`, walaupun bank bisa butuh beberapa hari untuk mengirim uangnya. Kode 406 dijawab `OUTCOME_AMBIGUOUS`, karena berarti `refund_key` itu sudah dipakai. Semua ini dibuat dari dokumentasi. Yang terbukti di sandbox hanya penolakannya: 404, 412, 414, dan 418. Refund yang berhasil **belum diuji**, karena tidak ada pembayaran di sandbox kami yang bisa dibayar dan di-refund.

Refund DANA dan ShopeePay di DOKU memakai [API refund SNAP](https://docs.doku.com/developers/accept-payments/direct-api/snap/integration-guide/e-wallet/shopeepay.md), penuh atau sebagian. `X-EXTERNAL-ID`-nya adalah `provider_key` refund, yang harus disimpan pemanggil sebelum mengirim, karena DOKU bisa mengembalikan uang lagi untuk ID yang berbeda. Refund yang jawabannya hilang dicari di `refundHistory` pada API status SNAP. Kode 409 dijawab `OUTCOME_AMBIGUOUS`, karena berarti nomor atau ID itu sudah dipakai. Refund yang melebihi sisa ditolak dengan 403, dan pembayaran yang tidak ada dengan 404. Semua itu sudah diuji di sandbox. Status refund `03` untuk tertunda dan `04` untuk gagal hanya berasal dari [dokumentasi](https://docs.doku.com/developers/get-started-with-doku-api/check-status-api/snap.md) dan **belum diuji**, karena sandbox belum pernah menjawabnya. Refund QRIS di DOKU belum ada.

`DATABASE_URL` harus menunjuk ke database `payment_provider` dengan user bernama sama. Saat mulai, service menjalankan berkas baru di `migrations/`. Database dan user-nya dibuat oleh `make databases` di payment-platform.

`OTEL_EXPORTER_OTLP_ENDPOINT` adalah alamat penerima trace, misalnya `http://jaeger:4317`. Jika kosong, trace tidak dikirim, tetapi log tetap memuat `trace_id`.

```bash
make test
make lint
make vuln
docker build -t provider-service .
```
