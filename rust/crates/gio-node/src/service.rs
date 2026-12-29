use std::cell::RefCell;
use std::fmt::Display;
use std::io::ErrorKind;
use std::rc::Rc;
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use gio_crypto::HmacKey;
use gio_format::range::{self, Range};
use gio_format::route::{self, Route};
use gio_format::{ShardName, auth};
use gio_obs::log::Logger;
use gio_store::Store;
use gio_types::{BlobId, Error};
use kinetio_http::stream::{BodyReader, ResponseWriter, write_file};
use kinetio_http::{HeaderList, Method, Request, Response, Service, StatusCode};

use crate::metrics::{Metrics, Op};

/// How much of a shard is read from the disk and sent at a time. Buffers up to
/// this size are reused by the HTTP server too. Of anything longer the kernel
/// sends the file itself, which takes another thread but no copies: at 64 KiB
/// both are as fast, at 128 KiB that is twice as fast.
const PIECE: usize = 64 << 10;

/// Buffers a core keeps.
const KEEP: usize = 64;

/// How long a sender may leave an upload hanging.
const STALLED: Duration = Duration::from_secs(60);

/// Serves the shard routes on one core.
pub(crate) struct Shards {
    pub(crate) store: Store,
    pub(crate) key: Rc<HmacKey>,
    pub(crate) metrics: Arc<Metrics>,
    pub(crate) log: Logger,
    pub(crate) buffers: RefCell<Vec<Vec<u8>>>,
}

/// How a request ended, without a status if the client left.
type Outcome = Option<StatusCode>;

impl Service for Shards {
    async fn call(&self, _: Request<'_>) -> Response {
        // Every request is a stream.
        Response::new(StatusCode::NOT_FOUND)
    }

    fn is_stream(&self, _: &Request<'_>) -> bool {
        true
    }

    async fn call_stream(&self, req: Request<'_>, body: BodyReader, out: ResponseWriter) {
        let started = Instant::now();
        let (op, outcome) = self.answer(&req, body, out).await;
        self.metrics.count(op, outcome.map(StatusCode::as_u16), started);
        self.log
            .debug("request")
            .field("method", req.method())
            .field("path", req.path())
            .field("status", outcome.map_or(0, StatusCode::as_u16));
    }
}

impl Shards {
    async fn answer(&self, req: &Request<'_>, body: BodyReader, out: ResponseWriter) -> (Op, Outcome) {
        let (method, path) = (req.method(), req.path());
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or(Duration::ZERO).as_secs();
        let signed = req.header(auth::HEADER);
        if !signed.is_some_and(|value| auth::verify(&self.key, method.as_str(), path, value, now)) {
            return (Op::Other, self.refuse(out, StatusCode::FORBIDDEN, "forbidden").await);
        }
        let reads = matches!(method, Method::Get | Method::Head);
        match route::parse(path) {
            Route::BadBlob => (Op::Other, self.refuse(out, StatusCode::BAD_REQUEST, "bad blob id").await),
            Route::BadIndex => {
                (Op::Other, self.refuse(out, StatusCode::BAD_REQUEST, "bad shard index").await)
            }
            Route::Unknown => (Op::Other, self.refuse(out, StatusCode::NOT_FOUND, "not found").await),
            Route::Shard(blob, index) if method == Method::Put => {
                (Op::Put, self.put(blob, index, req, body, out).await)
            }
            Route::Shard(blob, index) if reads => (Op::Get, self.get(blob, index, req, out).await),
            Route::Shard(blob, index) if method == Method::Delete => {
                (Op::Delete, self.delete(blob, Some(index), out).await)
            }
            Route::Blob(blob) if method == Method::Delete => (Op::Delete, self.delete(blob, None, out).await),
            Route::Blob(blob) if reads => (Op::Indexes, self.indexes(blob, out).await),
            Route::List if reads => (Op::List, self.list(out).await),
            _ => (Op::Other, self.refuse(out, StatusCode::METHOD_NOT_ALLOWED, "method not allowed").await),
        }
    }

    async fn put(
        &self,
        blob: BlobId,
        index: u8,
        req: &Request<'_>,
        mut body: BodyReader,
        out: ResponseWriter,
    ) -> Outcome {
        let length = req.header("content-length").and_then(|length| length.parse().ok());
        let mut buf = self.buffer();
        let stored = async {
            let mut upload = self.store.upload(blob, index, length).await?;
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

    async fn get(&self, blob: BlobId, index: u8, req: &Request<'_>, mut out: ResponseWriter) -> Outcome {
        let shard = match self.store.open(blob, index).await {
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

    async fn indexes(&self, blob: BlobId, out: ResponseWriter) -> Outcome {
        let found = match self.store.indexes(blob).await {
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

    async fn delete(&self, blob: BlobId, index: Option<u8>, out: ResponseWriter) -> Outcome {
        match self.store.delete(blob, index).await {
            Ok(()) => {
                out.respond(StatusCode::NO_CONTENT, HeaderList::new());
                Some(StatusCode::NO_CONTENT)
            }
            Err(err) => self.fail(out, "deleting a shard", blob, err).await,
        }
    }

    async fn list(&self, mut out: ResponseWriter) -> Outcome {
        let mut headers = HeaderList::new();
        let _ = headers.insert("content-type", "text/plain");
        out.send_head(StatusCode::OK, headers);
        let mut listing = self.store.listing();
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

    /// Answers a request that failed.
    async fn fail(&self, out: ResponseWriter, what: &str, blob: BlobId, err: Error) -> Outcome {
        let status = match err {
            Error::NotFound => StatusCode::NOT_FOUND,
            Error::Corrupt => StatusCode::BAD_REQUEST,
            _ => StatusCode::INTERNAL_SERVER_ERROR,
        };
        if err != Error::NotFound {
            self.log.error(what).field("blob", blob).field("err", err);
        }
        self.refuse(out, status, err).await
    }

    /// Breaks off a response that had started.
    fn cut_off(&self, out: ResponseWriter, what: &str, err: impl Display) -> Outcome {
        self.log.error(what).field("err", err);
        out.abort();
        Some(StatusCode::INTERNAL_SERVER_ERROR)
    }

    async fn refuse(&self, out: ResponseWriter, status: StatusCode, why: impl Display) -> Outcome {
        let mut buf = self.buffer();
        buf.clear();
        write(&mut buf, why);
        buf.push(b'\n');
        self.send(out, status, "text/plain; charset=utf-8", buf).await
    }

    async fn send(
        &self,
        mut out: ResponseWriter,
        status: StatusCode,
        kind: &'static str,
        mut body: Vec<u8>,
    ) -> Outcome {
        let mut headers = HeaderList::new();
        let _ = headers.insert("content-type", kind);
        out.send_sized_head(status, headers, body.len() as u64);
        out.write_vec(&mut body).await.ok()?;
        out.finish(None);
        self.keep(body);
        Some(status)
    }

    fn buffer(&self) -> Vec<u8> {
        let kept = self.buffers.try_borrow_mut().ok().and_then(|mut buffers| buffers.pop());
        kept.unwrap_or_default()
    }

    fn keep(&self, buf: Vec<u8>) {
        if let Ok(mut buffers) = self.buffers.try_borrow_mut()
            && buffers.len() < KEEP
            && (1..=PIECE).contains(&buf.capacity())
        {
            buffers.push(buf);
        }
    }
}

fn write(out: &mut Vec<u8>, value: impl Display) {
    // Writing to a Vec cannot fail.
    let _ = std::io::Write::write_fmt(out, format_args!("{value}"));
}

/// Says in the log that the scrubber set a shard aside.
pub(crate) fn log_corrupt(log: Logger, name: &ShardName) {
    log.error("corrupt shard set aside; the healer will rebuild it").field("shard", name.file_name());
}
