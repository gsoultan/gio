use std::cell::RefCell;
use std::fmt::Display;
use std::rc::Rc;
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use gio_cluster::Pace;
use gio_crypto::HmacKey;
use gio_erasure::Hasher;
use gio_format::route::{self, Route};
use gio_format::{ShardName, auth};
use gio_obs::log::Logger;
use gio_store::{Files, Store};
use gio_types::{BlobId, Error};
use kinetio_http::stream::{BodyReader, ResponseWriter};
use kinetio_http::{HeaderList, Method, Request, Response, Service, StatusCode};

use crate::members::Coded;
use crate::metrics::{Metrics, Op};

/// How much of a shard is read from the disk and sent at a time. Buffers up to
/// this size are reused by the HTTP server too. Of anything longer the kernel
/// sends the file itself, which takes another thread but no copies: at 64 KiB
/// both are as fast, at 128 KiB that is twice as fast.
pub(crate) const PIECE: usize = 64 << 10;

/// Buffers a core keeps.
const KEEP: usize = 64;

/// How long the other side may leave an upload or an answer hanging.
pub(crate) const STALLED: Duration = Duration::from_secs(300);

/// What a node stores, as one core sees it.
pub(crate) enum Kept {
    /// Shards, and blobs that are spread over the nodes of a cluster.
    Shards(Store, Coded),
    /// Blobs of a single node.
    Files(Files),
}

/// Answers requests on one core.
#[derive(Clone)]
pub(crate) struct Node(pub(crate) Rc<Core>);

pub(crate) struct Core {
    pub(crate) kept: Kept,
    pub(crate) key: Rc<HmacKey>,
    pub(crate) metrics: Arc<Metrics>,
    pub(crate) pace: Arc<Pace>,
    pub(crate) log: Logger,
    /// Used for blobs that are kept as files.
    pub(crate) hasher: Hasher,
    pub(crate) buffers: RefCell<Vec<Vec<u8>>>,
}

/// How a request ended, without a status if the client left.
pub(crate) type Outcome = Option<StatusCode>;

impl Service for Node {
    async fn call(&self, _: Request<'_>) -> Response {
        // Every request is a stream.
        Response::new(StatusCode::NOT_FOUND)
    }

    fn is_stream(&self, _: &Request<'_>) -> bool {
        true
    }

    async fn call_stream(&self, req: Request<'_>, body: BodyReader, out: ResponseWriter) {
        let started = Instant::now();
        let (op, outcome) = self.0.answer(&req, body, out).await;
        self.0.metrics.count(op, outcome.map(StatusCode::as_u16), started);
        self.0
            .log
            .debug("request")
            .field("method", req.method())
            .field("path", req.path())
            .field("status", outcome.map_or(0, StatusCode::as_u16));
    }
}

impl Core {
    async fn answer(&self, req: &Request<'_>, body: BodyReader, out: ResponseWriter) -> (Op, Outcome) {
        let (method, path) = (req.method(), req.path());
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or(Duration::ZERO).as_secs();
        let signed = req.header(auth::HEADER);
        if !signed.is_some_and(|value| auth::verify(&self.key, method.as_str(), path, value, now)) {
            return (Op::Other, self.refuse(out, StatusCode::FORBIDDEN, "forbidden").await);
        }
        let reads = matches!(method, Method::Get | Method::Head);
        let route = route::parse(path);
        // Everything but work in the background, which has to give way.
        let _running = match route {
            Route::Heal(_) | Route::Relayout(_) => None,
            _ => Some(self.pace.request()),
        };
        match (&self.kept, route) {
            (_, Route::BadBlob) => {
                return (Op::Other, self.refuse(out, StatusCode::BAD_REQUEST, "bad blob id").await);
            }
            (_, Route::BadIndex) => {
                return (Op::Other, self.refuse(out, StatusCode::BAD_REQUEST, "bad shard index").await);
            }
            (Kept::Files(files), Route::Blob(blob)) => match method {
                Method::Put => return (Op::PutBlob, self.put_file(files, blob, body, out).await),
                Method::Get => return (Op::GetBlob, self.get_file(files, blob, req, out).await),
                Method::Head => return (Op::StatBlob, self.stat_file(files, blob, out).await),
                Method::Delete => {
                    let deleted = files.delete(blob).await;
                    return (Op::DeleteBlob, self.deleted(out, blob, deleted).await);
                }
                _ => {}
            },
            (Kept::Shards(_, coded), Route::Blob(blob)) => {
                let Some(engine) = coded.engine() else {
                    return (Op::Other, self.unknown_members(out).await);
                };
                match method {
                    Method::Put => return (Op::PutBlob, self.put_blob(engine, blob, body, out).await),
                    Method::Get => return (Op::GetBlob, self.get_blob(engine, blob, req, out).await),
                    Method::Head => return (Op::StatBlob, self.stat_blob(engine, blob, out).await),
                    Method::Delete => {
                        engine.delete(blob).await;
                        return (Op::DeleteBlob, self.deleted(out, blob, Ok(())).await);
                    }
                    _ => {}
                }
            }
            (Kept::Shards(_, coded), Route::Cluster(hash)) if method == Method::Put => {
                return (Op::Members, self.set_members(coded, hash, body, out).await);
            }
            (Kept::Shards(store, _), Route::Shard(blob, index)) => match method {
                Method::Put => return (Op::Put, self.put(store, blob, index, req, body, out).await),
                Method::Get | Method::Head => {
                    return (Op::Get, self.get(store, blob, index, req, out).await);
                }
                Method::Delete => {
                    let deleted = store.delete(blob, Some(index)).await;
                    return (Op::Delete, self.deleted(out, blob, deleted).await);
                }
                _ => {}
            },
            (Kept::Shards(store, _), Route::Shards(blob)) => match method {
                Method::Get | Method::Head => return (Op::Indexes, self.indexes(store, blob, out).await),
                Method::Delete => {
                    let deleted = store.delete(blob, None).await;
                    return (Op::Delete, self.deleted(out, blob, deleted).await);
                }
                _ => {}
            },
            (Kept::Shards(store, _), Route::List) if reads => {
                return (Op::List, self.list(store, out).await);
            }
            // These two are in boxes, so that they do not make every request larger.
            (Kept::Shards(store, coded), Route::Heal(cutoff)) if method == Method::Post => {
                let Some(engine) = coded.engine() else {
                    return (Op::Other, self.unknown_members(out).await);
                };
                return (Op::Heal, Box::pin(self.heal(engine, store, path, cutoff, body, out)).await);
            }
            (Kept::Shards(_, coded), Route::Relayout(blob)) if method == Method::Post => {
                let Some(engine) = coded.engine() else {
                    return (Op::Other, self.unknown_members(out).await);
                };
                return (Op::Relayout, Box::pin(self.relayout(engine, blob, out)).await);
            }
            (Kept::Shards(..), Route::List | Route::Cluster(_) | Route::Heal(_) | Route::Relayout(_)) => {}
            (_, _) => return (Op::Other, self.refuse(out, StatusCode::NOT_FOUND, "not found").await),
        }
        (Op::Other, self.refuse(out, StatusCode::METHOD_NOT_ALLOWED, "method not allowed").await)
    }

    /// Answers a request that failed.
    pub(crate) async fn fail(&self, out: ResponseWriter, what: &str, blob: BlobId, err: Error) -> Outcome {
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

    pub(crate) async fn deleted(
        &self,
        out: ResponseWriter,
        blob: BlobId,
        deleted: Result<(), Error>,
    ) -> Outcome {
        match deleted {
            Ok(()) => {
                out.respond(StatusCode::NO_CONTENT, HeaderList::new());
                Some(StatusCode::NO_CONTENT)
            }
            Err(err) => self.fail(out, "deleting", blob, err).await,
        }
    }

    /// Breaks off a response that had started.
    pub(crate) fn cut_off(&self, out: ResponseWriter, what: &str, err: impl Display) -> Outcome {
        self.log.error(what).field("err", err);
        out.abort();
        Some(StatusCode::INTERNAL_SERVER_ERROR)
    }

    pub(crate) async fn refuse(&self, out: ResponseWriter, status: StatusCode, why: impl Display) -> Outcome {
        let mut buf = self.buffer();
        buf.clear();
        write(&mut buf, why);
        buf.push(b'\n');
        self.send(out, status, "text/plain; charset=utf-8", buf).await
    }

    pub(crate) async fn send(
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

    pub(crate) fn buffer(&self) -> Vec<u8> {
        let kept = self.buffers.try_borrow_mut().ok().and_then(|mut buffers| buffers.pop());
        kept.unwrap_or_default()
    }

    pub(crate) fn keep(&self, buf: Vec<u8>) {
        if let Ok(mut buffers) = self.buffers.try_borrow_mut()
            && buffers.len() < KEEP
            && (1..=PIECE).contains(&buf.capacity())
        {
            buffers.push(buf);
        }
    }
}

pub(crate) fn write(out: &mut Vec<u8>, value: impl Display) {
    // Writing to a Vec cannot fail.
    let _ = std::io::Write::write_fmt(out, format_args!("{value}"));
}

/// Says in the log that the scrubber set a shard aside.
pub(crate) fn log_corrupt(log: Logger, name: &ShardName) {
    log.error("corrupt shard set aside; the healer will rebuild it").field("shard", name.file_name());
}
