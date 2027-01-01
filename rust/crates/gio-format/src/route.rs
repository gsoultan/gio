//! The paths of the internal API's shard routes.

use gio_types::{BlobId, hex};

use crate::text::{Text, number};

/// What a path of the internal API names.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Route {
    /// `/_gio/v1/shard/<blob>/<index>`
    Shard(BlobId, u8),
    /// `/_gio/v1/shard/<blob>`: all shards of a blob.
    Shards(BlobId),
    /// `/_gio/v1/blob/<blob>`: the blob itself.
    Blob(BlobId),
    /// `/_gio/v1/cluster/<SHA-256>`: the list of the cluster's nodes. The path
    /// has the hash of the body in it, so that a signature covers that too.
    Cluster([u8; 32]),
    /// `/_gio/v1/shards`: the listing.
    List,
    /// `/_gio/v1/heal/<seconds since 1970>`: a pass of the healer, which may
    /// delete what nothing refers to if it was written before that time.
    Heal(u64),
    /// `/_gio/v1/relayout/<blob>`: gives a blob the layout that new ones get.
    Relayout(BlobId),
    /// A path of a shard or a blob with something that is not a blob id in it.
    BadBlob,
    /// A shard's path with something that is not a shard index in it.
    BadIndex,
    /// None of these.
    Unknown,
}

const SHARD: &str = "/_gio/v1/shard/";

/// The path of the listing.
pub const LIST: &str = "/_gio/v1/shards";

/// The path of shard `index` of `blob`, or of all its shards.
#[must_use]
pub fn shard(blob: BlobId, index: Option<u8>) -> Text<51> {
    let mut out = Text::new();
    out.push(SHARD.as_bytes());
    out.push(blob.hex().as_str().as_bytes());
    if let Some(index) = index {
        out.push(b"/");
        out.push_number(index.into());
    }
    out
}

/// Reads a path, without its query.
#[must_use]
pub fn parse(path: &str) -> Route {
    if path == LIST {
        return Route::List;
    }
    if let Some(blob) = path.strip_prefix("/_gio/v1/blob/") {
        return BlobId::parse(blob.as_bytes()).map_or(Route::BadBlob, Route::Blob);
    }
    if let Some(digits) = path.strip_prefix("/_gio/v1/cluster/") {
        return hex::decode(digits.as_bytes()).map_or(Route::Unknown, Route::Cluster);
    }
    if let Some(before) = path.strip_prefix("/_gio/v1/heal/") {
        return number(before.as_bytes()).map_or(Route::Unknown, Route::Heal);
    }
    if let Some(blob) = path.strip_prefix("/_gio/v1/relayout/") {
        return BlobId::parse(blob.as_bytes()).map_or(Route::BadBlob, Route::Relayout);
    }
    let Some(rest) = path.strip_prefix(SHARD).map(str::as_bytes) else {
        return Route::Unknown;
    };
    let mut parts = rest.split(|c| *c == b'/');
    let (blob, index, more) = (parts.next(), parts.next(), parts.next());
    if more.is_some() || blob.is_none_or(<[u8]>::is_empty) || index.is_some_and(<[u8]>::is_empty) {
        return Route::Unknown;
    }
    let Some(blob) = blob.and_then(BlobId::parse) else { return Route::BadBlob };
    match index.map(|index| number(index).and_then(|n| u8::try_from(n).ok())) {
        None => Route::Shards(blob),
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
            (&format!("/_gio/v1/shard/{BLOB}"), Route::Shards(blob)),
            (&format!("/_gio/v1/blob/{BLOB}"), Route::Blob(blob)),
            (&format!("/_gio/v1/blob/{BLOB}/"), Route::BadBlob),
            ("/_gio/v1/blob/", Route::BadBlob),
            (&format!("/_gio/v1/cluster/{}", "0f".repeat(32)), Route::Cluster([15; 32])),
            (&format!("/_gio/v1/cluster/{}", "0f".repeat(31)), Route::Unknown),
            ("/_gio/v1/cluster/", Route::Unknown),
            ("/_gio/v1/heal/1800000000", Route::Heal(1_800_000_000)),
            ("/_gio/v1/heal/", Route::Unknown),
            ("/_gio/v1/heal/-1", Route::Unknown),
            ("/_gio/v1/heal/1/", Route::Unknown),
            (&format!("/_gio/v1/relayout/{BLOB}"), Route::Relayout(blob)),
            ("/_gio/v1/relayout/", Route::BadBlob),
            ("/_gio/v1/relayout", Route::Unknown),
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
        assert_eq!(shard(blob, Some(255)).as_str(), format!("/_gio/v1/shard/{BLOB}/255"));
        assert_eq!(parse(shard(blob, None).as_str()), Route::Shards(blob));
    }
}
