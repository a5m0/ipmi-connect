# Supermicro boards with an ASPEED BMC (ATEN firmware)

From upstream's notes on an A1SRi-2558F by David Boreham
([mhamzahkhan/ipmi-connect](https://github.com/mhamzahkhan/ipmi-connect)): an ASPEED AST2400 running
ATEN firmware 2.23, where the [X8DTL-6F](supermicro-x8dtl-6f.md) has a Winbond WPCM450. **Nothing on
this page has been checked on hardware in this repository.** Supermicro used the same BMC and
firmware family across many boards of that era (X9, X10, A1), so others probably behave the same.

The web CGI, RFB handshake, input, power control and virtual media are the same as on the X8DTL-6F.
This page lists only what differs. The web server speaks TLS 1.2 only, with
`ECDHE-RSA-AES256-GCM-SHA384`, so it needs no consent to obsolete TLS.

## "KVM SSL": the KVM inside TLS

With the firmware's "KVM SSL" option on, the iKVM JNLP carries a `1` flag and a TLS port after the
usual arguments (`3520` by default):

```text
<host> <token> <token> null 5900 623 0 0 1 3520
```

That port carries the same RFB 3.8 dialogue as port 5900, inside TLS 1.2 with the web server's
certificate. The plain port stays open and accepts the same one-time ticket. Virtual media is not
covered: it still uses RC4 under a published key on port 623.

How `ipmi-connect` handles it:

- **Before login** it tries a TLS handshake on port 3520, only to learn the certificate, so that you
  can confirm it with the web server's. An open port does not prove that the option is on, so the
  consent dialog says the KVM is encrypted only if it is.
- **After login** the ticket decides. If it names a TLS port the client connects there and checks the
  certificate like any other. It never falls back to the plain port.
- **From then on** the device is remembered as having an encrypted KVM, and a plain ticket is refused.
  To accept one (say you turned the option off), forget the device and connect again.
- **On a port other than 3520** the certificate cannot be shown in advance. If it is neither already
  pinned (normally it is the web server's) nor signed by a trusted authority, you are asked about it
  after the login; nothing is sent on that port before you agree.

## Video: encoding `0x57`

Where the WPCM450 sends Hermon tiles (`0x59`), an ASPEED BMC sends its video engine's bitstream under
ATEN's encoding `0x57`. One rectangle covers the whole screen, and may redraw only the blocks that
changed, so the decoder keeps the previous picture. The payload is a 4-byte header and the bitstream:

| Offset | Size | Field |
| :--- | :--- | :--- |
| 0 | 1 | luma quantisation table selector, `0x0` to `0xB` |
| 1 | 1 | chroma quantisation table selector, `0x0` to `0xB` |
| 2 | 2 | chroma subsampling, big-endian: decimal `422` (16x16 macroblocks) or `444` (8x8 blocks) |
| 4 | | ASPEED bitstream, little-endian 32-bit words |

`internal/aspeed` decodes it: `422` is its 4:2:0 mode and `444` its 4:4:4 mode. Its tables cover
selectors `0` to `7`; `8` to `0xB`, which the BMC uses at its highest quality settings, decode with
empty tables.

Upstream saw 1280x1024 with selectors 4 and 7 and subsampling 422. It did not try power commands,
virtual media or mouse movement on that board.
