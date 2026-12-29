use std::io::ErrorKind;

use gio_format::range::{self, Range};
use gio_store::Store;
use gio_types::BlobId;
use kinetio_http::stream::{BodyReader, ResponseWriter, write_file};
use kinetio_http::{HeaderList, Method, Request, StatusCode};

use crate::service::{Core, Outcome, PIECE, STALLED, write};

/// The requests for this node's shards.
impl Core {
    pub(crate) async fn put(
        &self,
        store: &Store,
        blob: BlobId,
        index: u8,
        req: &Request<'_>,
        mut body: BodyReader,
        out: ResponseWriter,
    ) -> Outcome {
        let length = req.header("content-length").and_then(|length| length.parse().ok());
        let mut buf = self.buffer();
        let stored = async {
            let mut upload = store.upload(blob, index, length).await?;
            loop {
                buf.clear();
                match kinetio::time::timeout(STALLED, body.read(&mut buf)).await {
                    Ok(Ok(0)) => return upload.commit().await.map(|()| true),
                    Ok(Ok(n)) => {
                        upload.write(&mut buf).await?;
                        self.metrics.written.add(n as u64);
                    }
                    Ok(Err(_)) | Err(_) => return Ok(false),
                }
            }
        }
        .await;
        self.keep(buf);
        match stored {
            Ok(true) => {
                out.respond(StatusCode::OK, HeaderList::new());
                Some(StatusCode::OK)
            }
            Ok(false) => {
                out.abort();
                None
            }
            Err(err) => self.fail(out, "storing a shard", blob, err).await,
        }
    }

    pub(crate) async fn get(
        &self,
        store: &Store,
        blob: BlobId,
        index: u8,
        req: &Request<'_>,
        mut out: ResponseWriter,
    ) -> Outcome {
        let shard = match store.open(blob, index).await {
            Ok(shard) => shard,
            Err(err) => return self.fail(out, "opening a shard", blob, err).await,
        };
        let size = shard.size();
        let mut headers = HeaderList::new();
        // These are valid headers.
        let _ = headers.insert("content-type", "application/octet-stream");
        let _ = headers.insert("accept-ranges", "bytes");
        let (status, mut at, end) = match range::parse(req.header("range"), size) {
            Range::Whole => (StatusCode::OK, 0, size),
            Range::Part { start, end } => {
                let last = end.saturating_sub(1);
                let _ = headers.insert_fmt("content-range", format_args!("bytes {start}-{last}/{size}"));
                (StatusCode::PARTIAL_CONTENT, start, end)
            }
            Range::Unsatisfiable => {
                let status = StatusCode::RANGE_NOT_SATISFIABLE;
                let _ = headers.insert_fmt("content-range", format_args!("bytes */{size}"));
                out.send_sized_head(status, headers, 0);
                out.finish(None);
                return Some(status);
            }
        };
        let length = end.saturating_sub(at);
        if req.method() == Method::Head {
            out.send_sized_head(status, headers, length);
            out.finish(None);
            return Some(status);
        }
        if length > PIECE as u64 {
            out.send_sized_head(status, headers, length);
            return match write_file(&mut out, shard.into_file(), at, length).await {
                Ok(()) => {
                    self.metrics.read.add(length);
                    out.finish(None);
                    Some(status)
                }
                Err(err) if matches!(err.kind(), ErrorKind::ConnectionReset | ErrorKind::BrokenPipe) => None,
                Err(err) => self.cut_off(out, "sending a shard", err),
            };
        }
        let mut headers = Some(headers);
        let mut buf = self.buffer();
        while at < end {
            // Before the head, so that a disk that fails at once is an error
            // and not a response that breaks off.
            let left = usize::try_from(end.saturating_sub(at)).unwrap_or(usize::MAX);
            buf.clear();
            buf.reserve_exact(left.min(PIECE));
            if let Err(err) = shard.read(&mut buf, at).await {
                if headers.is_some() {
                    return self.fail(out, "reading a shard", blob, err).await;
                }
                return self.cut_off(out, "reading a shard", err);
            }
            buf.truncate(left);
            at = at.saturating_add(buf.len() as u64);
            self.metrics.read.add(buf.len() as u64);
            if let Some(headers) = headers.take() {
                out.send_sized_head(status, headers, length);
            }
            if out.write_vec(&mut buf).await.is_err() {
                return None;
            }
        }
        out.finish(None);
        self.keep(buf);
        Some(status)
    }

    pub(crate) async fn indexes(&self, store: &Store, blob: BlobId, out: ResponseWriter) -> Outcome {
        let found = match store.indexes(blob).await {
            Ok(found) => found,
            Err(err) => return self.fail(out, "looking for shards", blob, err).await,
        };
        let mut buf = self.buffer();
        buf.clear();
        buf.push(b'[');
        for index in found.iter() {
            if buf.len() > 1 {
                buf.push(b',');
            }
            write(&mut buf, index);
        }
        buf.extend_from_slice(b"]\n");
        self.send(out, StatusCode::OK, "application/json", buf).await
    }

    pub(crate) async fn list(&self, store: &Store, mut out: ResponseWriter) -> Outcome {
        let mut headers = HeaderList::new();
        let _ = headers.insert("content-type", "text/plain");
        out.send_head(StatusCode::OK, headers);
        let mut listing = store.listing();
        let mut buf = self.buffer();
        loop {
            buf.clear();
            match listing.next(&mut buf).await {
                Ok(false) => break,
                Ok(true) => {}
                Err(err) => {
                    // Cut off, because the healer would take the shards that
                    // are missing from it for lost.
                    return self.cut_off(out, "listing shards", err);
                }
            }
            if out.write_vec(&mut buf).await.is_err() {
                return None;
            }
        }
        out.finish(None);
        self.keep(buf);
        Some(StatusCode::OK)
    }
}
