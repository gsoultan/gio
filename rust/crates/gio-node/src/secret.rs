use std::path::Path;
use std::{fmt, fs, io};

use gio_crypto::{HmacKey, wipe};
use gio_format::auth::MIN_SECRET;
use kinetio_http::json::{Value, from_slice};

/// Why there is no secret.
#[derive(Debug)]
pub enum SecretError {
    /// The file cannot be read.
    Io(io::Error),
    /// The file is not a cluster file.
    NotClusterFile,
    /// The secret is too short to be one.
    TooShort,
}

impl fmt::Display for SecretError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Io(err) => err.fmt(f),
            Self::NotClusterFile => f.write_str("not a JSON object with a \"secret\""),
            Self::TooShort => write!(f, "the secret must be at least {MIN_SECRET} characters"),
        }
    }
}

impl std::error::Error for SecretError {}

fn key(secret: &[u8]) -> Result<HmacKey, SecretError> {
    if secret.len() < MIN_SECRET { Err(SecretError::TooShort) } else { Ok(HmacKey::new(secret)) }
}

/// Reads the secret from the cluster file that the Go node is started with.
///
/// # Errors
///
/// Fails if there is none in it, or it is too short.
pub fn from_cluster_file(path: &Path) -> Result<HmacKey, SecretError> {
    let mut file = fs::read(path).map_err(SecretError::Io)?;
    let parsed = from_slice::<Value>(&file).map_err(|_| SecretError::NotClusterFile);
    wipe(&mut file);
    let Value::Object(fields) = parsed? else { return Err(SecretError::NotClusterFile) };
    let secret = fields.into_iter().find(|(name, _)| name == "secret");
    let Some((_, Value::String(secret))) = secret else { return Err(SecretError::NotClusterFile) };
    let mut secret = secret.into_bytes();
    let key = key(&secret);
    wipe(&mut secret);
    key
}

/// Reads the secret from a file that holds nothing else. Space around it does
/// not count.
///
/// # Errors
///
/// Fails if the file cannot be read or the secret is too short.
pub fn from_file(path: &Path) -> Result<HmacKey, SecretError> {
    let mut file = fs::read(path).map_err(SecretError::Io)?;
    let key = key(file.trim_ascii());
    wipe(&mut file);
    key
}
