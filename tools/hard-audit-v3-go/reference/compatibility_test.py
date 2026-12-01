"""PUBLIC RFC8032 TEST3 test-only scalar formula; never operational signing."""
import hashlib

def identity_r_signature(message):
    seed=bytes.fromhex("c5aa8df43f9f837bedb7442f31dcb7b166d38535076f094b85ce3a2e0b4458f7")
    public=bytes.fromhex("fc51cd8e6218a1a38da47ed00230f0580816ed13ba3303ac5deb911548908025")
    expanded=bytearray(hashlib.sha512(seed).digest()[:32])
    expanded[0]&=248; expanded[31]&=63; expanded[31]|=64
    r=b"\x01"+b"\0"*31
    challenge=int.from_bytes(hashlib.sha512(r+public+message).digest(),"little")
    order=2**252+27742317777372353535851937790883648493
    return r+((challenge*int.from_bytes(expanded,"little"))%order).to_bytes(32,"little")
