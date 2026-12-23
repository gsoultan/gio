use crate::block::BLOCK;
use crate::{Sha256, wipe};

/// A key for HMAC-SHA256, with the part of the work that depends only on the
/// key already done. Keep one for as long as the secret is in use: a short
/// message then takes two block operations instead of four.
///
/// It is wiped when dropped, and has no `Debug`, so it cannot reach a log.
#[derive(Clone)]
pub struct HmacKey {
    inner: Sha256,
    outer: Sha256,
}

impl HmacKey {
    /// Prepares a key of any length.
    #[must_use]
    pub fn new(key: &[u8]) -> Self {
        let mut block = [0; BLOCK];
        if key.len() > BLOCK {
            let mut digest = Sha256::digest(key);
            for (to, from) in block.iter_mut().zip(&digest) {
                *to = *from;
            }
            wipe(&mut digest);
        } else {
            for (to, from) in block.iter_mut().zip(key) {
                *to = *from;
            }
        }
        let start = |pad: u8, block: &mut [u8; BLOCK]| {
            for byte in block.iter_mut() {
                *byte ^= pad;
            }
            let mut hash = Sha256::new();
            hash.update(block);
            hash
        };
        let inner = start(0x36, &mut block);
        // Undoes the first pad and applies the second.
        let outer = start(0x36 ^ 0x5c, &mut block);
        wipe(&mut block);
        Self { inner, outer }
    }

    /// Starts signing a message that comes in pieces.
    #[must_use]
    pub fn start(&self) -> Hmac {
        Hmac { inner: self.inner.clone(), outer: self.outer.clone() }
    }

    /// Signs one message.
    #[must_use]
    pub fn sign(&self, message: &[u8]) -> [u8; 32] {
        let mut mac = self.start();
        mac.update(message);
        mac.finish()
    }
}

impl Drop for HmacKey {
    fn drop(&mut self) {
        self.inner.wipe();
        self.outer.wipe();
    }
}

/// An HMAC-SHA256 in progress. Made by [`HmacKey::start`].
pub struct Hmac {
    inner: Sha256,
    outer: Sha256,
}

impl Hmac {
    /// Adds the next piece of the message.
    pub fn update(&mut self, data: &[u8]) {
        self.inner.update(data);
    }

    /// The signature.
    #[must_use]
    pub fn finish(mut self) -> [u8; 32] {
        self.outer.update(&self.inner.finish());
        self.outer.finish()
    }
}

impl Drop for Hmac {
    fn drop(&mut self) {
        self.inner.wipe();
        self.outer.wipe();
    }
}
