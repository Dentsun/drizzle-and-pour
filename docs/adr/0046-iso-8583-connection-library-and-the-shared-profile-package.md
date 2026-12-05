---
status: accepted
---

# ISO 8583 transport on moov-io/iso8583-connection v0.9.0, behind one profile package

Decided for M2 task 2.7, by the task's implementer on Denton's delegation. It settles how `card-auth` and `network-sim` talk ISO 8583 over TCP, and the one open item ADR 0030 left: the framing and connection code.

**Library.** `moov-io/iso8583-connection` v0.9.0 is adopted. It declares Go 1.23, requires `iso8583` v0.23.4, and the module's minimum-version selection keeps the repo's `iso8583` v0.26.1. It compiles and passes the package tests against v0.26.1 with `GOTOOLCHAIN=local`. v0.9.1 and v0.9.2 declare Go 1.26 and are not used. The library gives one connection with any number of requests in flight (a reply is matched to its request by an ID the caller defines), a read loop, a write loop and a small server that hands every inbound request to a handler in its own goroutine. It is already approved by ADR 0007. The fallback in the M2 plan (a hand-written two-byte framing loop) was not needed.

**One package owns the profile.** `platform/iso8583` is the only place that imports the library. It exports `Dial` and `Client.Send` for the simulator, and `NewServer` with a `Handler` for `card-auth`, so neither service sees library types. Both sides use the same reader and writer, so a message one side sends is a message the other accepts:

- **Reading.** The reader frames with a two-byte big-endian length (`ReadFrame` and `WriteFrame`, one `Write` per frame) and unpacks with `Unpack`, which keeps the strict checks (digits, 15-digit lifecycle ID, no trailing bytes, errors without the PAN). The library's own reader would hand back moov's `UnpackError`, which holds the raw message and the card number.
- **Writing.** `Pack` packs and then unpacks its own output, so a sender cannot emit what the profile refuses. A refusal is a `PackError`, which the library treats as "skip this message" instead of closing the connection.
- **Request ID.** A reply is matched by the second MTI digit (the class, equal for `0100` and `0110`), DE32, DE11 and DE7. The library default is DE11 alone, which would pair a `0410` with a `0110` that reuses a trace number.
- **Unparseable frames.** The library closes a connection on any read error that is not moov's `UnpackError`, and cannot answer a frame it could not unpack. The reader therefore reports a frame that fails `Unpack`, skips it and keeps the connection. The server answers it with `NewReply(partial, "30")`, built from the fields read before the failure, when the MTI is a request type; otherwise it drops it. This is ADR 0030's rule that an unparseable `0400` gets a `0410` with `30`, applied to any request type. A framing error (a short header or body) is fatal, because the stream is out of step.
- **Fields.** DE38, 39, 55, 70, 90 and 95 are added, and the MTIs `0110`, `0400`, `0410`, `0800`, `0810`. DE95 carries the new total in its first 12 digits and 30 zeros after them; a reversal without DE95 is a full reversal. DE90 is the original MTI, STAN, DE7 and DE32 (zero-padded to 11), then 11 zeros. Helpers cover DE62, DE95, DE90, DE42 (trimmed) and the reply for a request.

## Considered Options

- **A hand-written framing and connection loop:** no new module, and full control. It re-implements request matching, the write loop and shutdown that the library already has and tests. Kept as the fallback; not needed.
- **v0.9.2 of the connection library:** newest, but it declares Go 1.26 and the repo's toolchain is Go 1.25. Rejected.
- **The library's default reader and request ID:** less code, but a malformed frame cannot be answered, the raw message with the card number can reach an error value, and DE11 alone is a weak match key. Rejected.
- **Let each service import the library:** no wrapper, but two services would each need the same reader, writer and request ID. Rejected.

## Consequences

`github.com/moov-io/iso8583-connection` v0.9.0 is a direct dependency (no new indirect modules). Raising it past v0.9.0 needs the toolchain to move to Go 1.26 first. Two identical requests in flight at the same time on one connection share a request ID: the sender must wait for the first answer or its timeout before it retransmits, which both the network simulator's duplicate scenario and a real retransmission do. The server's per-request goroutines are unbounded; the process is the limit, as for any handler on this connection library. Required-field checks (DE2, DE4 and the rest per message type) stay with the caller, because a missing field is a business answer (`30`, `13`) and not a parse error.
