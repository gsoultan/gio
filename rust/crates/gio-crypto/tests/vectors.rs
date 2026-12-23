//! Published test vectors, and results of Go's standard library.

// Tests; the lints only know #[test] functions.
#![allow(clippy::arithmetic_side_effects, clippy::indexing_slicing)]

use gio_crypto::{HmacKey, Md5, Sha256, crc32c, equal};
use gio_test::data::{bytes, hex, path, text, vectors};
use gio_types::hex::decode;

#[test]
fn sha256_fips_180_4() {
    let million = vec![b'a'; if cfg!(miri) { 0 } else { 1_000_000 }];
    for (message, digest) in [
        (&b"abc"[..], "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"),
        (b"", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"),
        (
            b"abcdbcdecdefdefgefghfghighijhijkijkljklmklmnlmnomnopnopq",
            "248d6a61d20638b8e5c026930c3e6039a33ce45964ff2167f6ecedd419db06c1",
        ),
        (
            b"abcdefghbcdefghicdefghijdefghijkefghijklfghijklmghijklmnhijklmnoijklmnopjklmnopqklmnopqrlmnopqrsmnopqrstnopqrstu",
            "cf5b16a778af8380036ce59e7b0492370b249b11e8f07a51afac45037afee9d1",
        ),
        (&million, "cdc76e5c9914fb9281a1c7e284d73e67f1809a48a497200e046d39ccc7112cd0"),
    ] {
        if message.is_empty() && digest.starts_with("cdc7") {
            continue; // Miri skips the long one.
        }
        assert_eq!(hex(&Sha256::digest(message)), digest);
    }
}

#[test]
fn hmac_rfc_4231() {
    let sign = |key: &[u8], message: &[u8]| hex(&HmacKey::new(key).sign(message));
    assert_eq!(
        sign(&[0x0b; 20], b"Hi There"),
        "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7"
    );
    assert_eq!(
        sign(b"Jefe", b"what do ya want for nothing?"),
        "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"
    );
    assert_eq!(
        sign(&[0xaa; 20], &[0xdd; 50]),
        "773ea91e36800e46854db8ebd09181a72959098b3ef8c122d9635514ced565fe"
    );
    let key: Vec<u8> = (1..=25).collect();
    assert_eq!(sign(&key, &[0xcd; 50]), "82558a389a443c0ea4cc819899f2083a85f0faa3e578f8077a2e3ff46729665b");
    assert_eq!(
        sign(&[0xaa; 131], b"Test Using Larger Than Block-Size Key - Hash Key First"),
        "60e431591ee0b67f0d8a26aacbf5b77f8e0bc6213728c5140546040f0ee37f54"
    );
    assert_eq!(
        sign(
            &[0xaa; 131],
            b"This is a test using a larger than block-size key and a larger than block-size data. \
              The key needs to be hashed before being used by the HMAC algorithm."
        ),
        "9b09ffa71b942fcb27635fbcd5b0e944bfdc63644f0713938a7f51535c3a35e2"
    );
}

#[test]
fn md5_rfc_1321() {
    for (message, digest) in [
        ("", "d41d8cd98f00b204e9800998ecf8427e"),
        ("a", "0cc175b9c0f1b6a831c399e269772661"),
        ("abc", "900150983cd24fb0d6963f7d28e17f72"),
        ("message digest", "f96b697d7cb7938d525a2f31aaf161d0"),
        ("abcdefghijklmnopqrstuvwxyz", "c3fcd3d76192e4007dfb496cca67e13b"),
        (
            "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789",
            "d174ab98d277d9f5a5611c2c9f419d9f",
        ),
        (
            "12345678901234567890123456789012345678901234567890123456789012345678901234567890",
            "57edf4a22be3c955ac49da2e2107b67a",
        ),
    ] {
        assert_eq!(hex(&Md5::digest(message.as_bytes())), digest);
    }
}

#[test]
fn crc32c_rfc_3720() {
    assert_eq!(crc32c(&[0; 32]), 0x8a91_36aa);
    assert_eq!(crc32c(&[0xff; 32]), 0x62a8_ab43);
    assert_eq!(crc32c(b"123456789"), 0xe306_9283);
}

#[test]
#[cfg_attr(miri, ignore = "reads files")]
fn same_as_go() {
    for line in vectors("hashes.txt") {
        let number = |i: usize| line[i].parse::<u64>().unwrap();
        let (seed, len, key_len) = (number(0), number(1) as usize, number(2) as usize);
        let data = bytes(seed, len);
        assert_eq!(format!("{:08x}", crc32c(&data)), line[3], "CRC-32C of {len} bytes");
        assert_eq!(hex(&Md5::digest(&data)), line[4], "MD5 of {len} bytes");
        assert_eq!(hex(&Sha256::digest(&data)), line[5], "SHA-256 of {len} bytes");
        let key = HmacKey::new(&bytes(seed + 1, key_len));
        assert_eq!(hex(&key.sign(&data)), line[6], "HMAC of {len} bytes, key of {key_len}");
    }
}

/// The header that signs internal requests, as Go makes it.
#[test]
#[cfg_attr(miri, ignore = "reads files")]
fn request_signatures_same_as_go() {
    for line in vectors("auth.txt") {
        let [secret, method, path, time, header] = &line[..] else { panic!("{line:?}") };
        let mut mac = HmacKey::new(secret.as_bytes()).start();
        for part in [method, "\n", path, "\n", time] {
            mac.update(part.as_bytes());
        }
        let (at, signature) = header.split_once(':').unwrap();
        assert_eq!(at, time);
        assert!(equal(&mac.finish(), &decode::<32>(signature.as_bytes()).unwrap()));
    }
}

/// Every checksum inside the shard files the Go engine wrote.
#[test]
#[cfg_attr(miri, ignore = "reads files")]
fn golden_shards_check_out() {
    let index = text("golden/index.txt");
    let mut lines = index.lines().filter(|line| !line.starts_with('#') && !line.is_empty()).peekable();
    let mut files = 0;
    while let Some(line) = lines.next() {
        let field = |name: &str| {
            let word = line.split(' ').find_map(|word| word.strip_prefix(name)?.strip_prefix('='));
            word.unwrap_or_else(|| panic!("no {name} in {line}"))
        };
        let number = |name: &str| field(name).parse::<usize>().unwrap();
        let (data, block, len) = (number("data"), number("block"), number("len"));
        let content = bytes(number("seed") as u64, len);
        assert_eq!(hex(&Md5::digest(&content)), field("md5"));

        let mut rest = match field("file") {
            "-" => None,
            name => Some(std::fs::read(path(&format!("golden/{name}"))).unwrap()),
        };
        files += usize::from(rest.is_some());
        let mut index = 0;
        while let Some(shard) = lines.next_if(|line| line.starts_with("shard ")) {
            let words: Vec<_> = shard.split(' ').collect();
            let size: usize = words[2].strip_prefix("size=").unwrap().parse().unwrap();
            let Some(bytes) = rest.as_mut().map(|rest| rest.drain(..size).collect::<Vec<u8>>()) else {
                continue;
            };
            assert_eq!(hex(&Sha256::digest(&bytes)), words[3].strip_prefix("sha256=").unwrap());
            check_shard(&bytes, index, data, block, &content);
            index += 1;
        }
        assert!(rest.unwrap_or_default().is_empty(), "bytes left over after {line}");
    }
    assert!(files > 20, "only {files} golden files");
}

fn check_shard(file: &[u8], index: usize, data: usize, block: usize, content: &[u8]) {
    let (chunks, footer) = file.split_at(file.len() - 64);
    assert_eq!(&footer[..4], b"GIOS");
    assert_eq!(footer[7] as usize, index);
    assert_eq!(footer[24..40], Md5::digest(content));
    assert_eq!(footer[60..], crc32c(&footer[..60]).to_be_bytes());
    let mut chunks = chunks;
    for block in content.chunks(block) {
        let len = block.len().div_ceil(data);
        let (chunk, rest) = chunks.split_at(4 + len);
        assert_eq!(chunk[..4], crc32c(&chunk[4..]).to_be_bytes());
        if index < data {
            let mut want = block.chunks(len).nth(index).unwrap_or_default().to_vec();
            want.resize(len, 0);
            assert_eq!(chunk[4..], want, "data shard {index}");
        }
        chunks = rest;
    }
    assert!(chunks.is_empty());
}
