// Copyright 2026 Hanzo AI, Inc. All rights reserved.
// Licensed under the Apache License, Version 2.0.

//! Fail-closed Pure-PQ mTLS 1.3 (`ML-KEM-1024` + `ML-DSA-65/87`) and local
//! `0600` UDS (`/run/hanzo/zapdb.sock`) transport for binary ZAP `302` KV.
//!
//! Plaintext TCP, HTTP, and classical or hybrid TLS key exchange groups are
//! rejected fail-closed.

use crate::codec::{
    decode_kv_response, encode_kv_request_into, read_kv_frame_into, write_kv_frame, ZapKvValue,
    ZAP_KV_DEFAULT_PORT,
};
use crate::Error;
use rustls::client::Resumption;
use rustls::crypto::{aws_lc_rs, CryptoProvider, WebPkiSupportedAlgorithms};
use rustls::pki_types::{pem::PemObject, CertificateDer, PrivateKeyDer, ServerName};
use rustls::{
    ClientConfig, ClientConnection, NamedGroup, ProtocolVersion, RootCertStore, SignatureScheme,
    StreamOwned,
};
use std::io::{self, BufReader, Read, Write};
use std::net::{SocketAddr, TcpStream, ToSocketAddrs};
#[cfg(unix)]
use std::os::unix::net::UnixStream;
use std::path::{Path, PathBuf};
use std::sync::{Arc, OnceLock};
use std::time::Duration;
use webpki::aws_lc_rs::{ML_DSA_65, ML_DSA_87};

/// Default mounted Pure-PQ mTLS 1.3 bundle directory (`{ca.crt, tls.crt, tls.key}`).
pub const DEFAULT_ZAP_TLS_DIR: &str = "/etc/hanzo/pq-zap-tls";

/// Default Pure-PQ ZAP TLS SNI issued by the Hanzo PQ CA.
pub const DEFAULT_ZAP_SERVER_NAME: &str = "hanzo-pq-zap.internal";

/// Default local `0600` Unix domain socket served by `hanzod`.
pub const DEFAULT_UDS_PATH: &str = "/run/hanzo/zapdb.sock";

const PURE_PQ_CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
const PURE_PQ_HANDSHAKE_TIMEOUT: Duration = Duration::from_secs(10);

static PURE_PQ_MLDSA_ALGS: WebPkiSupportedAlgorithms = WebPkiSupportedAlgorithms {
    all: &[ML_DSA_65, ML_DSA_87],
    mapping: &[
        (SignatureScheme::ML_DSA_65, &[ML_DSA_65]),
        (SignatureScheme::ML_DSA_87, &[ML_DSA_87]),
    ],
};

/// Returns the fail-closed Pure-PQ `CryptoProvider` pinned exclusively to
/// `MLKEM1024` key exchange, TLS 1.3 cipher suites, and FIPS 204
/// `ML-DSA-65`/`ML-DSA-87` signature verification.
#[must_use]
pub fn pure_pq_zap_crypto_provider() -> Arc<CryptoProvider> {
    static PROVIDER: OnceLock<Arc<CryptoProvider>> = OnceLock::new();
    Arc::clone(PROVIDER.get_or_init(|| {
        let mut p = aws_lc_rs::default_provider();
        p.kx_groups = vec![aws_lc_rs::kx_group::MLKEM1024];
        p.cipher_suites
            .retain(|s| s.version() == &rustls::version::TLS13);
        p.signature_verification_algorithms = PURE_PQ_MLDSA_ALGS;
        Arc::new(p)
    }))
}

/// Fail-closed Pure-PQ mTLS 1.3 credentials for `zap+pq://` KV clients.
#[derive(Clone, Debug, Eq, PartialEq)]
pub struct PurePqTlsConfig {
    /// PEM-encoded client FIPS 204 `ML-DSA-65/87` certificate chain (`tls.crt`).
    pub cert_path: PathBuf,
    /// PEM-encoded client FIPS 204 `ML-DSA-65/87` private key (`tls.key`).
    pub key_path: PathBuf,
    /// PEM-encoded Pure-PQ CA certificate bundle (`ca.crt`).
    pub ca_path: PathBuf,
    /// Expected TLS SNI (`hanzo-pq-zap.internal`).
    pub server_name: String,
}

impl PurePqTlsConfig {
    /// Resolves `{ca.crt, tls.crt, tls.key}` and SNI from `ZAP_TLS_DIR` and
    /// `ZAP_TLS_SERVER_NAME`, falling back to [`DEFAULT_ZAP_TLS_DIR`] and
    /// [`DEFAULT_ZAP_SERVER_NAME`].
    pub fn from_env() -> Result<Self, Error> {
        let dir = env_var("ZAP_TLS_DIR")
            .map_or_else(|| PathBuf::from(DEFAULT_ZAP_TLS_DIR), PathBuf::from);
        let server_name =
            env_var("ZAP_TLS_SERVER_NAME").unwrap_or_else(|| DEFAULT_ZAP_SERVER_NAME.to_owned());
        Self::from_dir(&dir, server_name)
    }

    /// Resolves `{ca.crt, tls.crt, tls.key}` from `dir` with the given SNI.
    pub fn from_dir(dir: &Path, server_name: String) -> Result<Self, Error> {
        let cert_path =
            first_existing(dir, &["tls.crt", "client.crt", "cert.pem"]).ok_or_else(|| {
                Error::PurePqRequired(format!(
                    "Pure-PQ client certificate not found in {}",
                    dir.display()
                ))
            })?;
        let key_path =
            first_existing(dir, &["tls.key", "client.key", "key.pem"]).ok_or_else(|| {
                Error::PurePqRequired(format!(
                    "Pure-PQ client private key not found in {}",
                    dir.display()
                ))
            })?;
        let ca_path = first_existing(dir, &["ca.crt", "ca.pem"]).ok_or_else(|| {
            Error::PurePqRequired(format!("Pure-PQ CA bundle not found in {}", dir.display()))
        })?;
        let sn = server_name.trim();
        let server_name = if sn.is_empty() {
            DEFAULT_ZAP_SERVER_NAME.to_owned()
        } else {
            sn.to_owned()
        };
        Ok(Self {
            cert_path,
            key_path,
            ca_path,
            server_name,
        })
    }
}

/// Validated Hanzo KV endpoint URI (`unix://` or Pure-PQ `zap+pq://` only).
#[derive(Clone, Debug, Eq, PartialEq)]
pub enum Endpoint {
    /// Local `0600` Unix domain socket (e.g. `unix:///run/hanzo/zapdb.sock`).
    Unix { path: PathBuf, db: u32 },
    /// Remote or loopback Pure-PQ mTLS 1.3 ZAP `302` endpoint (e.g. `zap+pq://kv.zt:9999`).
    PurePqZap {
        addr: String,
        db: u32,
        username: Option<String>,
        password: Option<String>,
        tls_dir: Option<PathBuf>,
        server_name: Option<String>,
    },
}

impl Endpoint {
    /// Parses and validates a KV endpoint URI fail-closed.
    ///
    /// Accepted schemes:
    /// - `unix:///run/hanzo/zapdb.sock[?db=0]`
    /// - `zap+pq://[user:pass@]host[:9999][/db][?tls_dir=...&server_name=...]`
    /// - `zap+purepq://...`
    /// - `zap://...` (always enforces Pure-PQ mTLS 1.3; never plaintext)
    ///
    /// Plaintext schemes (`tcp://`, `http://`, etc.), classical TLS schemes,
    /// bare `host:port`, and `skip_verify=true` are rejected fail-closed.
    pub fn parse(uri: &str) -> Result<Self, Error> {
        let trimmed = uri.trim();
        if trimmed.is_empty()
            || trimmed
                .bytes()
                .any(|b| b.is_ascii_whitespace() || b.is_ascii_control())
        {
            return Err(Error::InvalidUrl(
                "kv zap: endpoint URI is empty or contains whitespace".into(),
            ));
        }

        let Some((scheme_raw, rest)) = trimmed.split_once("://") else {
            return Err(Error::PurePqRequired(format!(
                "kv zap: bare endpoint {trimmed:?} rejected; use unix:// or zap+pq://"
            )));
        };

        let scheme = scheme_raw.to_ascii_lowercase();
        match scheme.as_str() {
            "unix" => parse_unix_uri(rest),
            "zap+pq" | "zap+purepq" | "zap" => parse_zap_pq_uri(trimmed, rest),
            other => Err(Error::PurePqRequired(format!(
                "kv zap: unsupported or plaintext scheme {other:?}; only unix:// and zap+pq:// are permitted"
            ))),
        }
    }

    /// Returns the logical KV database index encoded in the URI.
    #[must_use]
    pub fn db(&self) -> u32 {
        match self {
            Self::Unix { db, .. } | Self::PurePqZap { db, .. } => *db,
        }
    }
}

fn parse_unix_uri(rest: &str) -> Result<Endpoint, Error> {
    let (path_raw, query) = match rest.split_once('?') {
        Some((p, q)) => (p, Some(q)),
        None => (rest, None),
    };
    if path_raw.is_empty() {
        return Err(Error::InvalidUrl(
            "kv zap: empty unix:// socket path".into(),
        ));
    }
    let mut db = 0u32;
    if let Some(q) = query {
        for pair in q.split('&').filter(|p| !p.is_empty()) {
            let (k, v) = pair.split_once('=').unwrap_or((pair, ""));
            match k {
                "db" => {
                    db = v.parse::<u32>().map_err(|_| {
                        Error::InvalidUrl(format!("kv zap: invalid unix db index {v:?}"))
                    })?;
                }
                "skip_verify" => reject_skip_verify(v)?,
                _ => {}
            }
        }
    }
    Ok(Endpoint::Unix {
        path: PathBuf::from(path_raw),
        db,
    })
}

fn parse_zap_pq_uri(raw: &str, rest: &str) -> Result<Endpoint, Error> {
    let (before_query, query) = match rest.split_once('?') {
        Some((a, b)) => (a, Some(b)),
        None => (rest, None),
    };
    let (authority, path) = match before_query.split_once('/') {
        Some((a, b)) => (a, Some(b)),
        None => (before_query, None),
    };

    let (username, password, host_port_raw) = match authority.rsplit_once('@') {
        Some((userinfo, hp)) => match userinfo.split_once(':') {
            Some((u, p)) => (
                (!u.is_empty()).then(|| u.to_owned()),
                (!p.is_empty()).then(|| p.to_owned()),
                hp,
            ),
            None => (
                None,
                (!userinfo.is_empty()).then(|| userinfo.to_owned()),
                hp,
            ),
        },
        None => (None, None, authority),
    };

    let addr = normalize_host_port(raw, host_port_raw, ZAP_KV_DEFAULT_PORT)?;

    let mut db = 0u32;
    if let Some(p) = path {
        let segments: Vec<&str> = p.split('/').filter(|s| !s.is_empty()).collect();
        match segments.as_slice() {
            [] => {}
            [single] => {
                db = single.parse::<u32>().map_err(|_| {
                    Error::InvalidUrl(format!("kv zap: invalid database index {single:?}"))
                })?;
            }
            _ => {
                return Err(Error::InvalidUrl(format!("kv zap: invalid URL path {p:?}")));
            }
        }
    }

    let mut tls_dir = None;
    let mut server_name = None;
    if let Some(q) = query {
        for pair in q.split('&').filter(|p| !p.is_empty()) {
            let (k, v) = pair.split_once('=').unwrap_or((pair, ""));
            match k {
                "tls_dir" if !v.trim().is_empty() => {
                    tls_dir = Some(PathBuf::from(v.trim()));
                }
                "server_name" if !v.trim().is_empty() => {
                    server_name = Some(v.trim().to_owned());
                }
                "db" if !v.trim().is_empty() => {
                    db = v.trim().parse::<u32>().map_err(|_| {
                        Error::InvalidUrl(format!("kv zap: invalid database index {v:?}"))
                    })?;
                }
                "skip_verify" => reject_skip_verify(v)?,
                _ => {}
            }
        }
    }

    Ok(Endpoint::PurePqZap {
        addr,
        db,
        username,
        password,
        tls_dir,
        server_name,
    })
}

fn reject_skip_verify(v: &str) -> Result<(), Error> {
    let lower = v.trim().to_ascii_lowercase();
    if !lower.is_empty() && lower != "false" && lower != "0" {
        return Err(Error::PurePqRequired(format!(
            "kv zap: skip_verify={v:?} is prohibited on Pure-PQ ZAP URLs"
        )));
    }
    Ok(())
}

fn normalize_host_port(raw: &str, authority: &str, default_port: u16) -> Result<String, Error> {
    let v = authority.trim();
    if v.is_empty() {
        return Err(Error::InvalidUrl(format!(
            "kv zap: missing host in {raw:?}"
        )));
    }
    if let Some(after_open) = v.strip_prefix('[') {
        let Some((host, tail)) = after_open.split_once(']') else {
            return Err(Error::InvalidUrl(format!(
                "kv zap: unterminated IPv6 host in {raw:?}"
            )));
        };
        if host.is_empty() {
            return Err(Error::InvalidUrl(format!(
                "kv zap: empty IPv6 host in {raw:?}"
            )));
        }
        if tail.is_empty() {
            return Ok(format!("[{host}]:{default_port}"));
        }
        let Some(port_s) = tail.strip_prefix(':') else {
            return Err(Error::InvalidUrl(format!(
                "kv zap: invalid IPv6 authority in {raw:?}"
            )));
        };
        let port: u16 = port_s
            .parse()
            .ok()
            .filter(|&p| p > 0)
            .ok_or_else(|| Error::InvalidUrl(format!("kv zap: invalid port in {raw:?}")))?;
        return Ok(format!("[{host}]:{port}"));
    }

    match v.rsplit_once(':') {
        Some((h, p)) => {
            if h.is_empty() || h.contains(':') {
                return Err(Error::InvalidUrl(format!(
                    "kv zap: invalid host:port in {raw:?}"
                )));
            }
            let port: u16 = p
                .parse()
                .ok()
                .filter(|&p| p > 0)
                .ok_or_else(|| Error::InvalidUrl(format!("kv zap: invalid port in {raw:?}")))?;
            Ok(format!("{h}:{port}"))
        }
        None => Ok(format!("{v}:{default_port}")),
    }
}

/// Builds a fail-closed Pure-PQ mTLS 1.3 `ClientConfig` pinned to
/// `ML-KEM-1024`, FIPS 204 `ML-DSA-65/87`, and TLS 1.3 session resumption.
pub fn build_pure_pq_client_config(tls: &PurePqTlsConfig) -> Result<Arc<ClientConfig>, Error> {
    let provider = pure_pq_zap_crypto_provider();
    let ca_certs = load_cert_chain(&tls.ca_path)?;
    let mut roots = RootCertStore::empty();
    for cert in ca_certs {
        roots
            .add(cert)
            .map_err(|e| Error::PurePqRequired(format!("add Pure-PQ CA cert: {e}")))?;
    }
    let client_certs = load_cert_chain(&tls.cert_path)?;
    let client_key = load_private_key(&tls.key_path)?;
    let signing = provider
        .key_provider
        .load_private_key(client_key.clone_key())
        .map_err(|e| Error::PurePqRequired(format!("load Pure-PQ client private key: {e}")))?;
    if signing
        .choose_scheme(&[SignatureScheme::ML_DSA_65, SignatureScheme::ML_DSA_87])
        .is_none()
    {
        return Err(Error::PurePqRequired(
            "Pure-PQ ZAP requires a FIPS 204 ML-DSA-65/87 client private key".into(),
        ));
    }

    let mut cfg = ClientConfig::builder_with_provider(provider)
        .with_protocol_versions(&[&rustls::version::TLS13])
        .map_err(|e| Error::PurePqRequired(format!("Pure-PQ TLS 1.3 config: {e}")))?
        .with_root_certificates(roots)
        .with_client_auth_cert(client_certs, client_key)
        .map_err(|e| Error::PurePqRequired(format!("Pure-PQ mTLS client cert: {e}")))?;
    cfg.alpn_protocols.clear();
    cfg.resumption = Resumption::in_memory_sessions(64);
    Ok(Arc::new(cfg))
}

fn verify_pure_pq_connection(conn: &ClientConnection) -> Result<(), Error> {
    if conn.protocol_version() != Some(ProtocolVersion::TLSv1_3) {
        return Err(Error::PurePqRequired("Pure-PQ ZAP requires TLS 1.3".into()));
    }
    if conn.negotiated_key_exchange_group().map(|g| g.name()) != Some(NamedGroup::MLKEM1024) {
        return Err(Error::PurePqRequired(
            "Pure-PQ ZAP requires MLKEM1024 key exchange".into(),
        ));
    }
    if conn.alpn_protocol().is_some() {
        return Err(Error::PurePqRequired(
            "Pure-PQ ZAP forbids ALPN negotiation".into(),
        ));
    }
    if conn.peer_certificates().is_none_or(|c| c.is_empty()) {
        return Err(Error::PurePqRequired(
            "Pure-PQ ZAP requires verified ML-DSA peer certificate chain".into(),
        ));
    }
    Ok(())
}

enum TransportStream {
    #[cfg(unix)]
    Unix(UnixStream),
    PurePqTls(Box<StreamOwned<ClientConnection, TcpStream>>),
}

impl Read for TransportStream {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        match self {
            #[cfg(unix)]
            Self::Unix(s) => s.read(buf),
            Self::PurePqTls(s) => s.read(buf),
        }
    }
}

impl Write for TransportStream {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        match self {
            #[cfg(unix)]
            Self::Unix(s) => s.write(buf),
            Self::PurePqTls(s) => s.write(buf),
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match self {
            #[cfg(unix)]
            Self::Unix(s) => s.flush(),
            Self::PurePqTls(s) => s.flush(),
        }
    }
}

const TRANSPORT_MAX_RETAINED_BUF: usize = 64 * 1024;
const TRANSPORT_SHRINK_TARGET: usize = 16 * 1024;

/// Active binary ZAP `302` connection over local `0600` UDS or Pure-PQ mTLS 1.3.
pub struct Transport {
    stream: BufReader<TransportStream>,
    tx_buf: Vec<u8>,
    rx_buf: Vec<u8>,
}

impl Transport {
    fn from_stream(stream: TransportStream) -> Self {
        Self {
            stream: BufReader::with_capacity(16 * 1024, stream),
            tx_buf: Vec::with_capacity(512),
            rx_buf: Vec::with_capacity(512),
        }
    }

    /// Connects to `endpoint`, resolving Pure-PQ TLS credentials from the URL
    /// or environment when targeting `zap+pq://`.
    pub fn connect(
        endpoint: &Endpoint,
        tls_override: Option<&PurePqTlsConfig>,
    ) -> Result<Self, Error> {
        match endpoint {
            Endpoint::Unix { path, .. } => Self::connect_unix(path),
            Endpoint::PurePqZap {
                addr,
                username,
                password,
                tls_dir,
                server_name,
                ..
            } => {
                let owned_tls;
                let tls = match tls_override {
                    Some(cfg) => cfg,
                    None => {
                        owned_tls =
                            resolve_endpoint_tls(tls_dir.as_deref(), server_name.as_deref())?;
                        &owned_tls
                    }
                };
                let mut tr = Self::connect_pure_pq(addr, tls)?;
                if let Some(pass) = password.as_deref() {
                    tr.authenticate(username.as_deref(), pass)?;
                }
                Ok(tr)
            }
        }
    }

    fn connect_unix(path: &Path) -> Result<Self, Error> {
        #[cfg(unix)]
        {
            let stream = UnixStream::connect(path)?;
            Ok(Self::from_stream(TransportStream::Unix(stream)))
        }
        #[cfg(not(unix))]
        {
            let _ = path;
            Err(Error::Io(io::Error::new(
                io::ErrorKind::Unsupported,
                "unix:// KV endpoints are only supported on Unix platforms",
            )))
        }
    }

    fn connect_pure_pq(addr: &str, tls: &PurePqTlsConfig) -> Result<Self, Error> {
        let tls_cfg = build_pure_pq_client_config(tls)?;
        let addrs: Vec<SocketAddr> = addr.to_socket_addrs()?.collect();
        if addrs.is_empty() {
            return Err(Error::Io(io::Error::new(
                io::ErrorKind::AddrNotAvailable,
                format!("no socket addresses resolved for {addr:?}"),
            )));
        }

        let mut connected = None;
        let mut last_err = None;
        for sa in addrs {
            match TcpStream::connect_timeout(&sa, PURE_PQ_CONNECT_TIMEOUT) {
                Ok(s) => {
                    connected = Some(s);
                    break;
                }
                Err(e) => last_err = Some(e),
            }
        }
        let mut tcp = connected.ok_or_else(|| {
            Error::Io(last_err.unwrap_or_else(|| {
                io::Error::new(io::ErrorKind::NotConnected, "Pure-PQ ZAP connect failed")
            }))
        })?;
        let _ = tcp.set_nodelay(true);
        let _ = tcp.set_read_timeout(Some(PURE_PQ_HANDSHAKE_TIMEOUT));
        let _ = tcp.set_write_timeout(Some(PURE_PQ_HANDSHAKE_TIMEOUT));

        let sni = ServerName::try_from(tls.server_name.clone()).map_err(|_| {
            Error::InvalidUrl(format!(
                "invalid Pure-PQ ZAP server name {:?}",
                tls.server_name
            ))
        })?;
        let mut conn = ClientConnection::new(tls_cfg, sni)
            .map_err(|e| Error::PurePqRequired(format!("init Pure-PQ ZAP TLS: {e}")))?;
        while conn.is_handshaking() {
            conn.complete_io(&mut tcp)?;
        }
        verify_pure_pq_connection(&conn)?;
        let _ = tcp.set_read_timeout(None);
        let _ = tcp.set_write_timeout(None);

        Ok(Self::from_stream(TransportStream::PurePqTls(Box::new(
            StreamOwned::new(conn, tcp),
        ))))
    }

    fn authenticate(&mut self, username: Option<&str>, password: &str) -> Result<(), Error> {
        let mut args: Vec<&[u8]> = Vec::with_capacity(2);
        if let Some(u) = username {
            args.push(u.as_bytes());
        }
        args.push(password.as_bytes());
        let (status, val) = self.round_trip_cmd(0, "AUTH", &args)?;
        match val {
            ZapKvValue::Error(msg) => Err(Error::Server(msg)),
            _ if status != 0 && status != 200 => {
                Err(Error::Server(format!("ERR AUTH failed (status={status})")))
            }
            _ => Ok(()),
        }
    }

    /// Encodes and sends one ZAP `302` command reusing internal tx/rx frame buffers.
    pub fn round_trip_cmd(
        &mut self,
        db: u32,
        op: &str,
        args: &[&[u8]],
    ) -> Result<(u32, ZapKvValue), Error> {
        encode_kv_request_into(&mut self.tx_buf, db, op, args)?;
        write_kv_frame(self.stream.get_mut(), &self.tx_buf)?;
        if self.tx_buf.capacity() > TRANSPORT_MAX_RETAINED_BUF {
            self.tx_buf.clear();
            self.tx_buf.shrink_to(TRANSPORT_SHRINK_TARGET);
        }
        read_kv_frame_into(&mut self.stream, &mut self.rx_buf)?;
        let decoded = decode_kv_response(&self.rx_buf);
        if self.rx_buf.capacity() > TRANSPORT_MAX_RETAINED_BUF {
            self.rx_buf.clear();
            self.rx_buf.shrink_to(TRANSPORT_SHRINK_TARGET);
        }
        decoded
    }

    /// Sends one pre-encoded ZAP `302` request frame and decodes the paired response frame.
    pub fn round_trip(&mut self, req_frame: &[u8]) -> Result<(u32, ZapKvValue), Error> {
        write_kv_frame(self.stream.get_mut(), req_frame)?;
        read_kv_frame_into(&mut self.stream, &mut self.rx_buf)?;
        let decoded = decode_kv_response(&self.rx_buf);
        if self.rx_buf.capacity() > TRANSPORT_MAX_RETAINED_BUF {
            self.rx_buf.clear();
            self.rx_buf.shrink_to(TRANSPORT_SHRINK_TARGET);
        }
        decoded
    }
}

fn resolve_endpoint_tls(
    tls_dir: Option<&Path>,
    server_name: Option<&str>,
) -> Result<PurePqTlsConfig, Error> {
    let dir = tls_dir
        .map(Path::to_path_buf)
        .or_else(|| env_var("ZAP_TLS_DIR").map(PathBuf::from))
        .unwrap_or_else(|| PathBuf::from(DEFAULT_ZAP_TLS_DIR));
    let sn = server_name
        .map(str::to_owned)
        .or_else(|| env_var("ZAP_TLS_SERVER_NAME"))
        .unwrap_or_else(|| DEFAULT_ZAP_SERVER_NAME.to_owned());
    PurePqTlsConfig::from_dir(&dir, sn)
}

fn env_var(key: &str) -> Option<String> {
    std::env::var(key)
        .ok()
        .map(|v| v.trim().to_owned())
        .filter(|v| !v.is_empty())
}

fn first_existing(dir: &Path, names: &[&str]) -> Option<PathBuf> {
    names.iter().map(|n| dir.join(n)).find(|p| p.is_file())
}

fn load_cert_chain(path: &Path) -> Result<Vec<CertificateDer<'static>>, Error> {
    let iter = CertificateDer::pem_file_iter(path)
        .map_err(|e| Error::PurePqRequired(format!("open Pure-PQ cert {}: {e}", path.display())))?;
    let mut certs = Vec::new();
    for item in iter {
        let cert = item.map_err(|e| {
            Error::PurePqRequired(format!("parse Pure-PQ cert {}: {e}", path.display()))
        })?;
        certs.push(cert);
    }
    if certs.is_empty() {
        return Err(Error::PurePqRequired(format!(
            "no certificates in {}",
            path.display()
        )));
    }
    Ok(certs)
}

fn load_private_key(path: &Path) -> Result<PrivateKeyDer<'static>, Error> {
    PrivateKeyDer::from_pem_file(path).map_err(|e| {
        Error::PurePqRequired(format!("load Pure-PQ private key {}: {e}", path.display()))
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_unix_and_pure_pq_zap_uris() {
        let ep = Endpoint::parse("unix:///run/hanzo/zapdb.sock").expect("parse unix");
        assert_eq!(
            ep,
            Endpoint::Unix {
                path: PathBuf::from("/run/hanzo/zapdb.sock"),
                db: 0,
            }
        );

        let ep2 = Endpoint::parse(
            "zap+pq://admin:secret@kv.zt:9999/2?tls_dir=/etc/hanzo/pq-zap-tls&server_name=kv.internal",
        )
        .expect("parse zap+pq");
        assert_eq!(
            ep2,
            Endpoint::PurePqZap {
                addr: "kv.zt:9999".into(),
                db: 2,
                username: Some("admin".into()),
                password: Some("secret".into()),
                tls_dir: Some(PathBuf::from("/etc/hanzo/pq-zap-tls")),
                server_name: Some("kv.internal".into()),
            }
        );

        let ep3 = Endpoint::parse("zap+purepq://[::1]/4").expect("parse ipv6");
        assert_eq!(
            ep3,
            Endpoint::PurePqZap {
                addr: "[::1]:9999".into(),
                db: 4,
                username: None,
                password: None,
                tls_dir: None,
                server_name: None,
            }
        );

        let ep4 = Endpoint::parse("zap://dgx.zt").expect("parse zap");
        assert_eq!(
            ep4,
            Endpoint::PurePqZap {
                addr: "dgx.zt:9999".into(),
                db: 0,
                username: None,
                password: None,
                tls_dir: None,
                server_name: None,
            }
        );
    }

    #[test]
    fn rejects_plaintext_and_insecure_urls_fail_closed() {
        for bad in [
            "tcp://127.0.0.1:9999",
            "redis://127.0.0.1:6379",
            "rediss://127.0.0.1:6379",
            "http://127.0.0.1:9999",
            "https://127.0.0.1:9999",
            "kv://127.0.0.1:6379",
            "kvs://127.0.0.1:6379",
            "127.0.0.1:9999",
            "zap+pq://127.0.0.1:9999?skip_verify=true",
            "zap+pq://127.0.0.1:9999?skip_verify=1",
            "zap+pq://127.0.0.1:9999?skip_verify=true&skip_verify=false",
            "unix://",
            "",
        ] {
            assert!(
                Endpoint::parse(bad).is_err(),
                "expected fail-closed rejection for {bad:?}"
            );
        }
    }

    #[test]
    fn crypto_provider_pins_strict_mlkem1024_and_mldsa_only() {
        let provider = pure_pq_zap_crypto_provider();
        let groups: Vec<NamedGroup> = provider.kx_groups.iter().map(|g| g.name()).collect();
        assert_eq!(groups, vec![NamedGroup::MLKEM1024]);

        let sig_schemes: Vec<SignatureScheme> = provider
            .signature_verification_algorithms
            .mapping
            .iter()
            .map(|(s, _)| *s)
            .collect();
        assert_eq!(
            sig_schemes,
            vec![SignatureScheme::ML_DSA_65, SignatureScheme::ML_DSA_87]
        );
    }
}
