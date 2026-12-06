# Supermicro boards with an ASPEED BMC (ATEN firmware)

Supermicro used ATEN firmware on Winbond WPCM450 BMCs (the [X8DTL-6F](supermicro-x8dtl-6f.md))
and, on later boards (X9, X10, A1 series), on ASPEED BMCs such as the AST2400. The web CGI, the
RFB handshake, input, power control and virtual media are the same; this page lists what
differs.

These notes come from the upstream project ([mhamzahkhan/ipmi-connect](https://github.com/mhamzahkhan/ipmi-connect),
`docs/supermicro-aspeed.md`), where a contributor tested an **A1SRi-2558F** (AST2400, firmware
2.23, vendor viewer `iKVM__V1.69.25`). That contributor also reported login, video and keyboard
working on an X9SRi-3F / X9SRE-3F and an H8SGL-F (both WPCM450, firmware 3.20). None of these
boards has been tried with this fork's code: here the "KVM SSL" support below is tested against a
fake BMC only.

## Web server: TLS 1.2 with GCM only

The A1SRi's web server accepts only TLS 1.2 with `ECDHE-RSA-AES256-GCM-SHA384`, and refuses the
CBC suites the X8DTL-6F needs. Both are covered: ECDHE GCM suites are offered by default, the
TLS 1.0 era suites only after the user's consent for obsolete TLS (see `internal/trust`).

## "KVM SSL": the TLS KVM port

With the firmware's "KVM SSL" option on, the iKVM JNLP carries two more arguments after the
virtual media port: a `1` flag and a port number, `3520` by default.

```text
<host> <token> <token> null 5900 623 0 0 1 3520
```

Port 3520 then carries the same RFB 3.8 dialogue as port 5900, inside TLS 1.2 with the same
certificate as the web server (on the A1SRi). The plain port 5900 stays open and accepts the same
one-time ticket.

How ipmi-connect handles it:

- **Before login**, the consent step probes port 3520 with a TLS handshake that is abandoned as
  soon as the certificate arrives. If it answers, its certificate is shown for review under the
  endpoint name `kvm-ssl` (merged with the web server's when they are the same certificate), and
  the insecure-channels list says the KVM is encrypted while the option stays on. Nothing
  answering there is the normal case on X8-era boards.
- **After login**, the ticket decides. A ticket with the TLS flag is used on its TLS port only,
  never on 5900, with the certificate checked by the device's trust policy. One deadline covers
  the TLS and RFB handshakes, so a port that accepts and then stalls fails the attempt and the
  client retries. A certificate the user has not accepted stops the session with a message
  instead of retrying.
- The flag arrives over the pinned web session, so it cannot be stripped in transit. That is why
  the probe does not use the `kvm` endpoint name, which records a TLS-capable KVM port so that
  losing TLS later is treated as a downgrade (as on Dell): turning "KVM SSL" off on a Supermicro
  is a settings change, not an attack.
- Virtual media is unaffected: still port 623 with RC4 under the vendor's published key, so these
  boards still need consent for unencrypted channels.

The certificate is only probed on the default port. If the firmware is set to another TLS port,
its certificate is first seen at connect time: if it differs from the web server's, the session
stops with an unknown-certificate message and cannot be approved in the dialog yet.

## Video: AST2100 (`0x57`)

Where the WPCM450 sends Hermon tiles (`0x59`), an ASPEED BMC sends its video engine's bitstream
under ATEN's encoding `0x57`. The payload is a 4-byte header (luma and chroma quantisation table
selectors, then the chroma subsampling as a big-endian `0x0422` or `0x0444`) followed by the
ASPEED bitstream, which `internal/aspeed` decodes (see `internal/supermicro/video_ast.go`). The
A1SRi sent 1280x1024 at selectors 4 and 7 with `422` subsampling.
