//! The signature on requests between gio's processes: the header
//! `X-Gio-Auth: <unix time>:<hex HMAC-SHA256>`, over the method, the path
//! without its query and the time, with a line break between them.

use gio_crypto::{HmacKey, equal};
use gio_types::hex;

use crate::text::{Text, number};

/// The header's name.
pub const HEADER: &str = "x-gio-auth";
/// How far a request's time may be from this machine's clock, in seconds.
pub const SKEW: u64 = 300;
/// The shortest secret a deployment may use, in bytes.
pub const MIN_SECRET: usize = 32;

/// The header's value for a request made at `time`, in seconds since 1970.
#[must_use]
pub fn sign(key: &HmacKey, method: &str, path: &str, time: u64) -> Text<85> {
    let mut out = Text::new();
    out.push_number(time);
    let mut mac = key.start();
    for part in [method.as_bytes(), b"\n", path.as_bytes(), b"\n", out.as_bytes()] {
        mac.update(part);
    }
    let mut digits = [0; 64];
    hex::encode(&mac.finish(), &mut digits);
    out.push(b":");
    out.push(&digits);
    out
}

/// Whether `value` is the signature of this request, made around `now`. How
/// long this takes says nothing about the right signature.
#[must_use]
pub fn verify(key: &HmacKey, method: &str, path: &str, value: &str, now: u64) -> bool {
    let Some((time, _)) = value.split_once(':') else { return false };
    let Some(time) = number(time.as_bytes()) else { return false };
    now.abs_diff(time) <= SKEW && equal(value.as_bytes(), sign(key, method, path, time).as_bytes())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_fresh_signatures_of_the_same_request_pass() {
        let key = HmacKey::new(b"0123456789abcdef0123456789abcdef");
        let (path, now) = ("/_gio/v1/shards", 1_700_000_000);
        let good = sign(&key, "GET", path, now);
        let good = good.as_str();
        assert!(verify(&key, "GET", path, good, now));
        assert!(verify(&key, "GET", path, good, now + SKEW));
        assert!(verify(&key, "GET", path, good, now - SKEW));
        assert!(!verify(&key, "GET", path, good, now + SKEW + 1));
        assert!(!verify(&key, "GET", path, good, now - SKEW - 1));
        assert!(!verify(&key, "PUT", path, good, now));
        assert!(!verify(&key, "GET", "/_gio/v1/shard", good, now));
        assert!(!verify(&HmacKey::new(b"another"), "GET", path, good, now));
        for bad in
            ["", ":", "1700000000", "1700000000:", &good[1..], &format!("{good}0"), &good.to_uppercase()]
        {
            assert!(!verify(&key, "GET", path, bad, now), "{bad}");
        }
        // The longest time there is still fits.
        assert_eq!(sign(&key, "GET", path, u64::MAX).as_str().len(), 85);
    }
}
