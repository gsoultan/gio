use std::cell::{Cell, RefCell};
use std::io::{ErrorKind, Write as _};
use std::rc::Rc;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use gio_crypto::HmacKey;
use gio_erasure::{Sink, Source, Transport};
use gio_format::{Indexes, auth, route};
use gio_store::{Listing, Shard, Store, Upload};
use gio_types::{BlobId, Error};
use kinetio::time::timeout;
use kinetio_http::client::{ClientConn, ClientError};

/// How long another node may take to accept a connection.
const CONNECT: Duration = Duration::from_secs(2);

/// For how long a node whose machine did not answer is not asked again, so that
/// not every request waits for it.
const SILENT: Duration = Duration::from_secs(5);

/// How long a node may take to answer, or to take or send the next piece.
const ANSWER: Duration = Duration::from_secs(30);

/// How long a node may take to have a whole shard on its disk.
const COMMIT: Duration = Duration::from_secs(120);

/// Unused connections a core keeps to each node, and for how long: shorter than
/// nodes keep them, so that a request never picks one that is being closed.
const KEEP: usize = 64;
const KEEP_FOR: Duration = Duration::from_secs(60);

/// The longest answer without a shard in it that is read.
const SHORT: usize = 4 << 10;

/// Another node, as one core reaches it.
pub(crate) struct Peer {
    host: Box<str>,
    port: u16,
    idle: RefCell<Vec<Conn>>,
    silent: Cell<Option<Instant>>,
}

/// A connection, with the buffer that its requests are written in.
pub(crate) struct Conn {
    client: ClientConn,
    head: Vec<u8>,
    /// When it was last used.
    used: Instant,
    /// Whether it had carried a request before this one.
    kept: bool,
}

impl Peer {
    /// `host` is a name or an address, an IPv6 one without brackets.
    pub(crate) fn new(host: &str, port: u16) -> Self {
        Self { host: host.into(), port, idle: RefCell::default(), silent: Cell::new(None) }
    }

    /// Whether this is the way to that node.
    pub(crate) fn is_at(&self, host: &str, port: u16) -> bool {
        *self.host == *host && self.port == port
    }

    /// Closes connections that were not needed for a while.
    pub(crate) fn trim(&self) {
        if let Ok(mut idle) = self.idle.try_borrow_mut() {
            idle.retain(|conn| conn.used.elapsed() < KEEP_FOR);
        }
    }

    /// A connection from an earlier request, or a new one.
    async fn connect(&self) -> Result<Conn, Error> {
        let kept = self.idle.try_borrow_mut().ok().and_then(|mut idle| idle.pop());
        if let Some(conn) = kept.filter(|conn| conn.used.elapsed() < KEEP_FOR) {
            return Ok(conn);
        }
        if self.silent.get().is_some_and(|since| since.elapsed() < SILENT) {
            return Err(Error::Io(ErrorKind::NotConnected));
        }
        let connected = ClientConn::connect(&self.host, self.port, None, CONNECT).await;
        self.silent.set(matches!(connected, Err(ClientError::TimedOut)).then(Instant::now));
        let client = connected.map_err(|err| failed(&err))?;
        Ok(Conn { client, head: Vec::with_capacity(512), used: Instant::now(), kept: false })
    }

    /// Takes a connection back once its request is done.
    fn keep(&self, mut conn: Conn) {
        if conn.client.is_reusable()
            && let Ok(mut idle) = self.idle.try_borrow_mut()
            && idle.len() < KEEP
        {
            (conn.used, conn.kept) = (Instant::now(), true);
            idle.push(conn);
        }
    }

    /// Closes the unused connections: one was closed by the node, which then was
    /// likely restarted.
    fn forget(&self) {
        let idle = self.idle.try_borrow_mut().map(|mut idle| std::mem::take(&mut *idle));
        drop(idle);
    }
}

fn failed(err: &ClientError) -> Error {
    Error::Io(match err {
        ClientError::Io(err) | ClientError::Connect(err) | ClientError::Resolve(err) => err.kind(),
        ClientError::TimedOut => ErrorKind::TimedOut,
        _ => ErrorKind::InvalidData,
    })
}

const LATE: Error = Error::Io(ErrorKind::TimedOut);

/// Which bytes of a shard a request is for.
enum Bytes {
    All,
    From(u64, u64),
    Last(u64),
}

impl Conn {
    /// Writes the start of a request's head.
    fn head(&mut self, key: &HmacKey, peer: &Peer, method: &str, path: &str) {
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or(Duration::ZERO).as_secs();
        let signed = auth::sign(key, method, path, now);
        self.head.clear();
        // Writing to a Vec cannot fail.
        let _ = write!(self.head, "{method} {path} HTTP/1.1\r\nhost: ");
        let _ = match peer.host.contains(':') {
            true => write!(self.head, "[{}]:{}", peer.host, peer.port),
            false => write!(self.head, "{}:{}", peer.host, peer.port),
        };
        let _ = write!(self.head, "\r\n{}: {signed}\r\n", auth::HEADER);
    }

    /// Reads what is left of a short answer.
    async fn rest(&mut self) -> Result<&[u8], Error> {
        self.head.clear();
        loop {
            let read = timeout(ANSWER, self.client.read_body(&mut self.head)).await;
            match read.map_err(|_| LATE)?.map_err(|err| failed(&err))? {
                0 => return Ok(&self.head),
                _ if self.head.len() > SHORT => return Err(Error::Io(ErrorKind::InvalidData)),
                _ => {}
            }
        }
    }
}

/// How the engine reaches this node's shards and those of others.
pub(crate) struct Nodes {
    pub(crate) store: Store,
    pub(crate) key: Rc<HmacKey>,
}

/// Where a node is.
#[derive(Clone)]
pub(crate) enum Place {
    Here,
    There(Rc<Peer>),
}

impl Nodes {
    /// Sends a request without a body. Those can be repeated, so it does not
    /// matter if the node had closed a connection that was kept. Returns the
    /// status, and the connection to read the answer from.
    async fn ask(
        &self,
        peer: &Peer,
        method: &str,
        path: &str,
        bytes: Bytes,
        mut on_header: impl FnMut(&str, &str),
    ) -> Result<Conn, Error> {
        loop {
            let mut conn = peer.connect().await?;
            conn.head(&self.key, peer, method, path);
            let _ = match bytes {
                Bytes::All => Ok(()),
                Bytes::From(start, end) => {
                    write!(conn.head, "range: bytes={start}-{}\r\n", end.saturating_sub(1))
                }
                Bytes::Last(count) => write!(conn.head, "range: bytes=-{count}\r\n"),
            };
            conn.head.extend_from_slice(b"\r\n");
            let answer = conn.client.start(&mut conn.head, false, &mut on_header);
            let status = match timeout(ANSWER, answer).await {
                Ok(Ok(response)) => response.status.as_u16(),
                Ok(Err(err)) if err.stale && conn.kept => {
                    // None is left after this, so the next is a new one.
                    peer.forget();
                    continue;
                }
                Ok(Err(err)) => return Err(failed(&err.error)),
                Err(_) => return Err(LATE),
            };
            if (200..300).contains(&status) {
                return Ok(conn);
            }
            if conn.rest().await.is_ok() {
                peer.keep(conn);
            }
            return Err(if status == 404 { Error::NotFound } else { Error::Io(ErrorKind::Other) });
        }
    }
}

/// A shard on its way to a node.
pub(crate) enum Outgoing {
    Here(Upload),
    There { peer: Rc<Peer>, conn: Conn },
}

impl Sink for Outgoing {
    async fn write(&mut self, piece: &mut Vec<u8>) -> Result<(), Error> {
        match self {
            Self::Here(upload) => upload.write(piece).await,
            Self::There { peer, conn } => {
                let sent = timeout(ANSWER, conn.client.send_body(piece)).await.map_err(|_| LATE)?;
                sent.map_err(|err| closed(peer, conn.kept && err.stale, &err.error))
            }
        }
    }

    async fn commit(self) -> Result<(), Error> {
        match self {
            Self::Here(upload) => upload.commit().await,
            Self::There { peer, mut conn } => {
                let answer = timeout(COMMIT, conn.client.respond(|_, _| {})).await.map_err(|_| LATE)?;
                let status = answer.map_err(|err| closed(&peer, conn.kept && err.stale, &err.error))?.status;
                if conn.rest().await.is_ok() {
                    peer.keep(conn);
                }
                if status.as_u16() == 200 { Ok(()) } else { Err(Error::Io(ErrorKind::Other)) }
            }
        }
    }
}

/// The error for a connection that failed while a shard was sent.
fn closed(peer: &Peer, stale: bool, err: &ClientError) -> Error {
    if stale {
        peer.forget();
        return Error::Io(ErrorKind::ConnectionAborted);
    }
    failed(err)
}

/// A shard, or a listing of them, that is read from a node.
pub(crate) enum Incoming {
    Here { shard: Shard, at: u64, end: u64 },
    Listing(Box<Listing>),
    There { peer: Rc<Peer>, conn: Option<Conn> },
}

impl Source for Incoming {
    async fn read(&mut self, out: &mut Vec<u8>) -> Result<usize, Error> {
        match self {
            Self::Here { shard, at, end } => {
                if at >= end {
                    return Ok(0);
                }
                let before = out.len();
                if out.capacity() == before {
                    out.reserve(SHORT);
                }
                shard.read(out, *at).await?;
                let left = usize::try_from(end.saturating_sub(*at)).unwrap_or(usize::MAX);
                let read = out.len().saturating_sub(before).min(left);
                out.truncate(before.saturating_add(read));
                *at = at.saturating_add(read as u64);
                Ok(read)
            }
            Self::Listing(listing) => {
                let before = out.len();
                // There may be nothing to add and more to come.
                while listing.next(out).await? && out.len() == before {}
                Ok(out.len().saturating_sub(before))
            }
            Self::There { conn, .. } => {
                let Some(conn) = conn else { return Ok(0) };
                let read = timeout(ANSWER, conn.client.read_body(out)).await.map_err(|_| LATE)?;
                read.map_err(|err| failed(&err))
            }
        }
    }
}

impl Drop for Incoming {
    fn drop(&mut self) {
        // One that was not read to its end is not reusable.
        if let Self::There { peer, conn } = self
            && let Some(conn) = conn.take()
        {
            peer.keep(conn);
        }
    }
}

impl Transport for Nodes {
    type Node = Place;
    type Sink = Outgoing;
    type Source = Incoming;

    async fn put(
        &self,
        node: &Place,
        blob: BlobId,
        index: u8,
        length: Option<u64>,
    ) -> Result<Outgoing, Error> {
        let peer = match node {
            Place::Here => return Ok(Outgoing::Here(self.store.upload(blob, index, length).await?)),
            Place::There(peer) => peer.clone(),
        };
        let mut conn = peer.connect().await?;
        conn.head(&self.key, &peer, "PUT", route::shard(blob, Some(index)).as_str());
        let _ = match length {
            Some(length) => write!(conn.head, "content-length: {length}\r\n\r\n"),
            None => write!(conn.head, "transfer-encoding: chunked\r\n\r\n"),
        };
        let sent = timeout(ANSWER, conn.client.send_head(&mut conn.head, length)).await.map_err(|_| LATE)?;
        sent.map_err(|err| closed(&peer, conn.kept && err.stale, &err.error))?;
        Ok(Outgoing::There { peer, conn })
    }

    async fn get(
        &self,
        node: &Place,
        blob: BlobId,
        index: u8,
        at: u64,
        length: u64,
    ) -> Result<Incoming, Error> {
        let end = at.saturating_add(length);
        match node {
            Place::Here => {
                let shard = self.store.open(blob, index).await?;
                if shard.size() < end { Err(Error::Corrupt) } else { Ok(Incoming::Here { shard, at, end }) }
            }
            Place::There(peer) => {
                let path = route::shard(blob, Some(index));
                let conn = self.ask(peer, "GET", path.as_str(), Bytes::From(at, end), |_, _| {}).await?;
                Ok(Incoming::There { peer: peer.clone(), conn: Some(conn) })
            }
        }
    }

    async fn tail(
        &self,
        node: &Place,
        blob: BlobId,
        index: u8,
        length: u64,
        out: &mut Vec<u8>,
    ) -> Result<u64, Error> {
        out.clear();
        let room = usize::try_from(length).map_err(|_| Error::Corrupt)?;
        out.reserve(room);
        let (mut source, size) = match node {
            Place::Here => {
                let shard = self.store.open(blob, index).await?;
                let end = shard.size();
                (Incoming::Here { shard, at: end.saturating_sub(length), end }, Some(end))
            }
            Place::There(peer) => {
                let (mut size, path) = (None, route::shard(blob, Some(index)));
                let conn = self.ask(peer, "GET", path.as_str(), Bytes::Last(length), |name, value| {
                    // `bytes 5-9/10`
                    if name.eq_ignore_ascii_case("content-range") {
                        size = value.rsplit_once('/').and_then(|(_, size)| size.parse().ok());
                    }
                });
                let conn = conn.await?;
                (Incoming::There { peer: peer.clone(), conn: Some(conn) }, size)
            }
        };
        while source.read(out).await? > 0 {
            if out.len() > room {
                return Err(Error::Corrupt);
            }
        }
        size.filter(|size| length.min(*size) == out.len() as u64).ok_or(Error::Corrupt)
    }

    async fn indexes(&self, node: &Place, blob: BlobId) -> Result<Indexes, Error> {
        match node {
            Place::Here => self.store.indexes(blob).await,
            Place::There(peer) => {
                let path = route::shard(blob, None);
                let mut conn = self.ask(peer, "GET", path.as_str(), Bytes::All, |_, _| {}).await?;
                let found = Indexes::parse(conn.rest().await?).ok_or(Error::Io(ErrorKind::InvalidData));
                peer.keep(conn);
                found
            }
        }
    }

    async fn delete(&self, node: &Place, blob: BlobId, index: Option<u8>) -> Result<(), Error> {
        match node {
            Place::Here => self.store.delete(blob, index).await,
            Place::There(peer) => {
                let path = route::shard(blob, index);
                let mut conn = self.ask(peer, "DELETE", path.as_str(), Bytes::All, |_, _| {}).await?;
                conn.rest().await?;
                peer.keep(conn);
                Ok(())
            }
        }
    }

    async fn list(&self, node: &Place) -> Result<Incoming, Error> {
        Ok(match node {
            Place::Here => Incoming::Listing(Box::new(self.store.listing())),
            Place::There(peer) => {
                let conn = self.ask(peer, "GET", route::LIST, Bytes::All, |_, _| {}).await?;
                Incoming::There { peer: peer.clone(), conn: Some(conn) }
            }
        })
    }
}
