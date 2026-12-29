//! The paths of the internal API's shard routes.

use gio_types::BlobId;

use crate::text::number;

/// What a path of the internal API names.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Route {
    /// `/_gio/v1/shard/<blob>/<index>`
    Shard(BlobId, u8),
    /// `/_gio/v1/shard/<blob>`: all shards of a blob.
    Blob(BlobId),
    /// `/_gio/v1/shards`: the listing.
    List,
    /// A shard's path with something that is not a blob id in it.
    BadBlob,
    /// A shard's path with something that is not a shard index in it.
    BadIndex,
    /// None of these.
    Unknown,
}

/// Reads a path, without its query.
#[must_use]
pub fn parse(path: &str) -> Route {
    if path == "/_gio/v1/shards" {
        return Route::List;
    }
    let Some(rest) = path.strip_prefix("/_gio/v1/shard/").map(str::as_bytes) else {
        return Route::Unknown;
    };
    let mut parts = rest.split(|c| *c == b'/');
    let (blob, index, more) = (parts.next(), parts.next(), parts.next());
    if more.is_some() || blob.is_none_or(<[u8]>::is_empty) || index.is_some_and(<[u8]>::is_empty) {
        return Route::Unknown;
    }
    let Some(blob) = blob.and_then(BlobId::parse) else { return Route::BadBlob };
    match index.map(|index| number(index).and_then(|n| u8::try_from(n).ok())) {
        None => Route::Blob(blob),
        Some(Some(index)) => Route::Shard(blob, index),
        Some(None) => Route::BadIndex,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn routes() {
        const BLOB: &str = "d3928f764c3adfbc4bbbb211b0e7430c";
        let blob = BLOB.parse().unwrap();
        for (path, want) in [
            ("/_gio/v1/shards", Route::List),
            (&format!("/_gio/v1/shard/{BLOB}"), Route::Blob(blob)),
            (&format!("/_gio/v1/shard/{BLOB}/0"), Route::Shard(blob, 0)),
            (&format!("/_gio/v1/shard/{BLOB}/255"), Route::Shard(blob, 255)),
            (&format!("/_gio/v1/shard/{BLOB}/256"), Route::BadIndex),
            (&format!("/_gio/v1/shard/{BLOB}/-1"), Route::BadIndex),
            (&format!("/_gio/v1/shard/{BLOB}/x"), Route::BadIndex),
            (&format!("/_gio/v1/shard/{BLOB}0/1"), Route::BadBlob),
            ("/_gio/v1/shard/../0", Route::BadBlob),
            (&format!("/_gio/v1/shard/{BLOB}/"), Route::Unknown),
            (&format!("/_gio/v1/shard/{BLOB}/1/2"), Route::Unknown),
            ("/_gio/v1/shard/", Route::Unknown),
            ("/_gio/v1/shards/", Route::Unknown),
            ("/", Route::Unknown),
            ("", Route::Unknown),
        ] {
            assert_eq!(parse(path), want, "{path}");
        }
    }
}
