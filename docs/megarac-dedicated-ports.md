# MegaRAC boards with dedicated ports

The ASUS ASMB8-iKVM tunnels its KVM and virtual media through the web port
([asus-asmb8-ikvm.md](asus-asmb8-ikvm.md)). Other AMI MegaRAC SP boards, such as the Lenovo
ThinkServer RD450X, give the KVM and each virtual drive a port of its own. The launch says which:
without `-singleportenabled 1`, ipmi-connect uses the dedicated ports.

**Not tested on hardware here.** The protocol comes from
[upstream](https://github.com/mhamzahkhan/ipmi-connect) (PR 25, Anton Musin), which tested it on an
RD450X with MegaRAC 2.36 and 2.43. Detection, certificates and consent are this project's own, and
have only run against simulated BMCs. The login, HID reports and frame format are those of the ASMB8.

## Ports

| Service | JNLP argument | Default with TLS | Default without |
| :--- | :--- | ---: | ---: |
| KVM | `-kvmport` | 7582 | 7578 |
| CD/DVD | `-cdport` | 5124 | 5120 |
| Floppy | `-fdport` | 5126 | 5122 |
| Removable disk | `-hdport` | 5127 | 5123 |

`-kvmsecure 0` and `-vmsecure 0` mean the BMC's settings turn encryption off. A missing, malformed or
repeated flag means TLS, and a missing or invalid port means the default. `-webcookie` may be absent.

## Certificates and consent

- The KVM port's certificate is known only after login, because the launch names the port. If it is
  not the web server's, you are asked to confirm it then, and the console connects after that.
  Nothing but a TLS hello is sent on the KVM port before you agree.
- If the KVM or virtual media is unencrypted, you are asked first, and the badge is red.
- Once a device's KVM has been encrypted, an unencrypted one is refused until you agree again.
- A media port with a certificate of its own is refused: there is no way to confirm it yet.
- Upstream can log in over plain HTTP. ipmi-connect does not: it would send the password unencrypted.

## Session

Messages have the ASMB8's 8-byte IVTP header. The BMC speaks first.

1. BMC: session accepted (23).
2. Client: connection complete (58, empty), then validate (18) with 373 bytes: a zero, the token (129
   bytes), the client's IP address (65), the user (129) and the client's MAC address with dashes
   (49), each padded with zeros.
3. BMC: validation result (19), 1 for success.
4. Client: resume (6).

The client then sends a keepalive (57) every 5 seconds. A full picture is requested with message 5,
not the ASMB8's 11.

## Video

Colours are converted from limited range (16 to 235) with quantisers read as signed bytes, as AMI's
own decoder does; tests check digests of that decoder's output. The ASMB8 keeps the full-range
conversion it was verified with. For widths that are not a multiple of 16, upstream reproduces a
skew in AMI's 4:2:0 layout; ipmi-connect clips blocks at the right edge instead. Nobody has compared
the two on a real picture of such a width.

On all MegaRAC boards, byte 45 of the frame header set to 1 means that chroma uses the luma
quantiser tables.

## Virtual media

Each drive has its own connection, open while an image is in it, so all three can be used at once
and the ASMB8's two-minute wait does not apply. The framing is the ASMB8's
([asus-asmb8-ikvm.md](asus-asmb8-ikvm.md)), except that:

- Replies also carry the data length in the first four bytes of the body.
- The reply to a WRITE echoes the whole request, its data included, with both data lengths 0.
  Upstream recorded floppy and removable disk writes as working on the RD450X with this form.
- The sense of a failed command is in the reply and also stays pending for REQUEST SENSE.
- MODE SELECT (0x15, 0x55) succeeds and changes nothing.
- AMI's private opcodes (0xF0 and up) get an empty success.

## Detection

These boards may send `Server: lighttpd`, as Supermicro's do, so the login page's title (`Megarac
SP`) is checked first, then `/rpc/WEBSES/validate.asp`, then whether port 7582 is open. An
unencrypted KVM shares port 7578 with the Dell C6220 II. MegaRAC speaks first there and the Dell
waits, so ipmi-connect listens for a second before deciding.
