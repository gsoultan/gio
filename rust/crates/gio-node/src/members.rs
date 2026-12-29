use std::cell::Cell;
use std::io;
use std::num::NonZeroU8;
use std::path::{Path, PathBuf};
use std::rc::Rc;
use std::sync::atomic::AtomicU64;
use std::sync::atomic::Ordering::{Acquire, Release};
use std::sync::{Arc, Mutex, PoisonError};

use gio_erasure::{Cluster, Layout, Member};
use kinetio_http::json::{Value, from_slice};

use crate::nodes::{Nodes, Peer, Place};

/// The nodes of the cluster, as the Go node sent them. Every core makes its own
/// [`Cluster`] of them.
#[derive(Debug, PartialEq, Eq)]
pub(crate) struct Members {
    layout: Layout,
    nodes: Vec<Node>,
}

#[derive(Debug, PartialEq, Eq)]
struct Node {
    name: Box<str>,
    active: bool,
    /// Its host and port, unless it is this node.
    address: Option<(Box<str>, u16)>,
}

impl Members {
    /// Reads the JSON that the Go node sends:
    ///
    /// ```json
    /// {"self": "n1", "data": 4, "parity": 2, "nodes": [
    ///   {"id": "n1", "active": true},
    ///   {"id": "n2", "active": true, "url": "http://10.0.0.2:9000"}]}
    /// ```
    ///
    /// # Errors
    ///
    /// Says what is wrong with it.
    pub(crate) fn parse(json: &[u8]) -> Result<Self, &'static str> {
        let value = from_slice::<Value>(json).map_err(|_| "not JSON")?;
        let count = |name| {
            let Some(Value::Number(number)) = value.get(name) else {
                return Err("data and parity must be numbers");
            };
            number.as_u64().and_then(|n| u8::try_from(n).ok()).ok_or("data and parity must be at most 255")
        };
        let data = NonZeroU8::new(count("data")?).ok_or("data must be at least 1")?;
        let layout = Layout { data, parity: count("parity")? };
        if layout.shards() > usize::from(u8::MAX) {
            return Err("data and parity must be at most 255 together");
        }
        let own = value.get("self").and_then(Value::as_str).ok_or("self must be a node's id")?;
        let Some(Value::Array(list)) = value.get("nodes") else { return Err("nodes must be a list") };
        let mut nodes: Vec<Node> = Vec::with_capacity(list.len());
        for node in list {
            let name = node.get("id").and_then(Value::as_str).ok_or("every node must have an id")?;
            if nodes.iter().any(|other| *other.name == *name) {
                return Err("a node is there twice");
            }
            let Some(Value::Bool(active)) = node.get("active") else {
                return Err("active must be true or false");
            };
            let address = if name == own {
                None
            } else {
                let url = node.get("url").and_then(Value::as_str).and_then(address);
                Some(url.ok_or("every other node must have a url like http://host:port")?)
            };
            nodes.push(Node { name: name.into(), active: *active, address });
        }
        Ok(Self { layout, nodes })
    }

    /// What one core works with. It keeps the connections it had `before`.
    pub(crate) fn cluster(&self, before: &Cluster<Place>) -> Cluster<Place> {
        let known = |host: &str, port| {
            before.members.iter().find_map(|member| match &member.node {
                Place::There(peer) if peer.is_at(host, port) => Some(peer.clone()),
                _ => None,
            })
        };
        let members = self.nodes.iter().map(|node| {
            let place = match &node.address {
                None => Place::Here,
                Some((host, port)) => {
                    Place::There(known(host, *port).unwrap_or_else(|| Rc::new(Peer::new(host, *port))))
                }
            };
            Member { name: node.name.clone(), active: node.active, node: place }
        });
        let local = self.nodes.iter().position(|node| node.address.is_none());
        Cluster { members: members.collect(), local, layout: self.layout }
    }
}

/// The host and port of `http://host:port`.
fn address(url: &str) -> Option<(Box<str>, u16)> {
    let rest = url.strip_prefix("http://")?;
    let rest = rest.strip_suffix('/').unwrap_or(rest);
    if rest.contains(|c: char| c.is_whitespace() || c.is_control() || "/?#@".contains(c)) {
        return None;
    }
    let (host, port) = match rest.strip_prefix('[') {
        Some(rest) => {
            let (host, port) = rest.split_once(']')?;
            (host, if port.is_empty() { None } else { Some(port.strip_prefix(':')?) })
        }
        None => match rest.split_once(':') {
            Some((host, port)) => (host, Some(port)),
            None => (rest, None),
        },
    };
    let port = port.map_or(Some(80), |port| port.parse().ok())?;
    (!host.is_empty()).then(|| (host.into(), port))
}

/// The list all cores share, and its number: zero while there is none.
#[derive(Debug)]
pub(crate) struct Current {
    number: AtomicU64,
    members: Mutex<Option<Arc<Members>>>,
    /// Where it is kept for the next start.
    file: PathBuf,
}

impl Current {
    /// Starts with the list that was used last, so that a restart goes unnoticed.
    /// The Go node sends every list before it relies on it, and the first when it
    /// starts, so this one is either still right or not used.
    pub(crate) fn open(dir: &Path) -> Self {
        let file = dir.join("members.json");
        let last = std::fs::read(&file).ok().and_then(|json| Members::parse(&json).ok());
        Self { number: AtomicU64::new(last.is_some().into()), members: Mutex::new(last.map(Arc::new)), file }
    }

    /// Every request that comes after this uses `members`, on every core. `json`
    /// is what they were read from. Blocks for a moment.
    ///
    /// # Errors
    ///
    /// Fails if the list cannot be kept. Nothing changes then.
    pub(crate) fn set(&self, members: Members, json: &[u8]) -> io::Result<()> {
        let mut current = self.members.lock().unwrap_or_else(PoisonError::into_inner);
        if current.as_deref() != Some(&members) {
            let new = self.file.with_extension("new");
            std::fs::write(&new, json)?;
            std::fs::rename(&new, &self.file)?;
            *current = Some(Arc::new(members));
            self.number.store(self.number.load(Acquire).saturating_add(1), Release);
        }
        Ok(())
    }

    /// The number of the list there is now.
    pub(crate) fn number(&self) -> u64 {
        self.number.load(Acquire)
    }

    fn get(&self) -> (u64, Option<Arc<Members>>) {
        let current = self.members.lock().unwrap_or_else(PoisonError::into_inner);
        (self.number(), current.clone())
    }
}

/// One core's erasure-coding engine, which follows the list.
pub(crate) struct Coded {
    engine: gio_erasure::Engine<Nodes>,
    current: Arc<Current>,
    number: Cell<u64>,
}

impl Coded {
    pub(crate) fn new(nodes: Nodes, options: gio_erasure::Options, current: Arc<Current>) -> Self {
        let none = Cluster { members: Vec::new(), local: None, layout: Layout::SINGLE };
        let engine = gio_erasure::Engine::new(nodes, none, options);
        Self { engine, current, number: Cell::new(0) }
    }

    /// The engine, unless the Go node has not sent the list yet.
    pub(crate) fn engine(&self) -> Option<&gio_erasure::Engine<Nodes>> {
        // No lock unless the list has changed.
        if self.current.number() != self.number.get() {
            let (number, members) = self.current.get();
            if let Some(members) = members {
                self.engine.set_cluster(members.cluster(&self.engine.cluster()));
                self.number.set(number);
            }
        }
        (self.number.get() > 0).then_some(&self.engine)
    }

    /// Gives back memory and connections that are not needed any more.
    pub(crate) fn trim(&self) {
        self.engine.trim();
        for member in &self.engine.cluster().members {
            if let Place::There(peer) = &member.node {
                peer.trim();
            }
        }
    }

    pub(crate) fn current(&self) -> &Current {
        &self.current
    }
}

#[cfg(test)]
mod tests {
    #![allow(clippy::unwrap_used)]
    use super::*;

    #[test]
    fn addresses() {
        let some = |host: &str, port| Some((host.into(), port));
        for (url, want) in [
            ("http://10.0.0.1:9000", some("10.0.0.1", 9000)),
            ("http://node-1:9000/", some("node-1", 9000)),
            ("http://node-1", some("node-1", 80)),
            ("http://[::1]:9000", some("::1", 9000)),
            ("http://[::1]", some("::1", 80)),
            ("https://node-1:9000", None),
            ("http://node-1:9000/x", None),
            ("http://a@node-1:9000", None),
            ("http://node-1:x", None),
            ("http://node-1:99999", None),
            ("http://:9000", None),
            ("http://a\r\nb:1", None),
            ("node-1:9000", None),
            ("", None),
        ] {
            assert_eq!(address(url), want, "{url}");
        }
    }

    #[test]
    fn lists() {
        let good = br#"{"self":"n1","data":2,"parity":1,"epoch":3,"nodes":[{"id":"n1","active":true},
            {"id":"n2","active":false,"url":"http://b:1","raft":"b:2"}]}"#;
        let members = Members::parse(good).unwrap();
        let none = Cluster { members: Vec::new(), local: None, layout: Layout::SINGLE };
        let cluster = members.cluster(&none);
        assert_eq!((cluster.local, cluster.members.len(), cluster.layout.shards()), (Some(0), 2, 3));
        assert!(!cluster.members.last().unwrap().active);
        // The way to a node outlives a new list.
        let again = members.cluster(&cluster);
        let peer = |cluster: &Cluster<Place>| match &cluster.members.last().unwrap().node {
            Place::There(peer) => peer.clone(),
            Place::Here => panic!("not there"),
        };
        assert!(Rc::ptr_eq(&peer(&cluster), &peer(&again)));
        for bad in [
            "",
            "[]",
            "{}",
            r#"{"self":"a","data":0,"parity":0,"nodes":[]}"#,
            r#"{"self":"a","data":200,"parity":100,"nodes":[]}"#,
            r#"{"data":1,"parity":0,"nodes":[]}"#,
            r#"{"self":"a","data":1,"parity":0}"#,
            r#"{"self":"a","data":1,"parity":0,"nodes":[{"id":"a"}]}"#,
            r#"{"self":"a","data":1,"parity":0,"nodes":[{"id":"b","active":true}]}"#,
            r#"{"self":"a","data":1,"parity":0,"nodes":[{"id":"a","active":true},{"id":"a","active":true}]}"#,
        ] {
            assert!(Members::parse(bad.as_bytes()).is_err(), "{bad}");
        }
    }
}
