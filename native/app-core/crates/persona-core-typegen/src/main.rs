//! Generates the clients' codecs for the core's wire types (`persona_core_runtime::wire`), bincode encoded.
//!
//!     cargo run -p persona-core-typegen            # writes the generated sources
//!     cargo run -p persona-core-typegen -- --check # fails when they are out of date
//!
use std::path::{Path, PathBuf};

use persona_core_runtime::wire::{
    Action, ChatEvent, ChatPatch, ChatSnapshot, Config, Effect, ListOp, Payload, Request, WireBatch,
};
use serde_generate::{CodeGeneratorConfig, Encoding, SourceInstaller, swift};
use serde_reflection::{Registry, Tracer, TracerConfig};

fn registry() -> Registry {
    let mut tracer = Tracer::new(TracerConfig::default());
    tracer.trace_simple_type::<Request>().expect("Request");
    tracer.trace_simple_type::<ListOp>().expect("ListOp");
    tracer.trace_simple_type::<ChatEvent>().expect("ChatEvent");
    tracer.trace_simple_type::<WireBatch>().expect("WireBatch");
    tracer.trace_simple_type::<ChatSnapshot>().expect("ChatSnapshot");
    tracer.trace_simple_type::<Config>().expect("Config");
    tracer.trace_simple_type::<Action>().expect("Action");
    tracer.trace_simple_type::<Payload>().expect("Payload");
    tracer.trace_simple_type::<Effect>().expect("Effect");
    tracer.trace_simple_type::<ChatPatch>().expect("ChatPatch");
    tracer.registry().expect("every wire type is traced")
}

fn write_swift(root: &Path, registry: &Registry) {
    let config = CodeGeneratorConfig::new("PersonaCoreWire".to_owned()).with_encodings([Encoding::Bincode]);
    let installer = swift::Installer::new(root.to_path_buf());
    installer.install_module(&config, registry).expect("Swift codecs");
    installer.install_serde_runtime().expect("Swift serde runtime");
    let path = root.join("Sources/PersonaCoreWire/PersonaCoreWire.swift");
    let mut source = std::fs::read_to_string(&path).expect("generated Swift codecs");
    // `PersonaCoreWire` is the public wire module; its value types live in the generator's one-file namespace.
    source = source
        .replace("import Serde", "import PersonaCoreSerde")
        .replace("PersonaCoreSerde.", "PersonaCoreWire.");
    // The upstream generator predates strict concurrency. Every wire type contains only value types, so each can
    // promise Sendable without wrapping the C handle or weakening the compiler's isolation checks.
    for name in registry.keys() {
        source = source.replace(
            &format!("struct {name}: Hashable {{"),
            &format!("struct {name}: Hashable, Sendable {{"),
        );
        source = source.replace(
            &format!("enum {name}: Hashable {{"),
            &format!("enum {name}: Hashable, Sendable {{"),
        );
    }
    while source.ends_with("\n\n") {
        source.pop();
    }
    std::fs::write(path, source).expect("mark generated codecs Sendable");
    for (file, conformance) in [
        ("Int128.swift", "\nextension Int128: Sendable {}\n"),
        ("UInt128.swift", "\nextension UInt128: Sendable {}\n"),
        ("Unit.swift", "\nextension Unit: Sendable {}\n"),
        (
            "Indirect.swift",
            "\nextension Indirect: Sendable where T: Sendable {}\n",
        ),
        (
            "Tuple2.swift",
            "\nextension Tuple2: Sendable where T0: Sendable, T1: Sendable {}\n",
        ),
        (
            "Tuple3.swift",
            "\nextension Tuple3: Sendable where T0: Sendable, T1: Sendable, T2: Sendable {}\n",
        ),
        (
            "Tuple4.swift",
            "\nextension Tuple4: Sendable where T0: Sendable, T1: Sendable, T2: Sendable, T3: Sendable {}\n",
        ),
        (
            "Tuple5.swift",
            "\nextension Tuple5: Sendable where T0: Sendable, T1: Sendable, T2: Sendable, T3: Sendable, T4: Sendable {}\n",
        ),
        (
            "Tuple6.swift",
            "\nextension Tuple6: Sendable where T0: Sendable, T1: Sendable, T2: Sendable, T3: Sendable, T4: Sendable, T5: Sendable {}\n",
        ),
    ] {
        let path = root.join("Sources/Serde").join(file);
        let mut source = std::fs::read_to_string(&path).expect("generated serde runtime");
        source.push_str(conformance);
        std::fs::write(path, source).expect("mark serde value Sendable");
    }
}

fn files(root: &Path) -> Vec<(PathBuf, Vec<u8>)> {
    let mut out = Vec::new();
    let mut stack = vec![root.to_path_buf()];
    while let Some(dir) = stack.pop() {
        let Ok(entries) = std::fs::read_dir(&dir) else { continue };
        for entry in entries {
            let path = entry.expect("directory entry").path();
            if path.is_dir() {
                stack.push(path);
            } else {
                let relative = path.strip_prefix(root).expect("under root").to_path_buf();
                out.push((relative, std::fs::read(&path).expect("read")));
            }
        }
    }
    out.sort();
    out
}

fn generated_swift(root: &Path) -> Vec<(PathBuf, Vec<u8>)> {
    ["PersonaCoreWire", "Serde"]
        .iter()
        .flat_map(|dir| files(&root.join("Sources").join(dir)))
        .collect()
}

fn main() {
    let repository = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../../..");
    let swift_root = repository.join("apple/Packages/PersonaCore");
    let registry = registry();
    if std::env::args().any(|a| a == "--check") {
        let scratch = std::env::temp_dir().join(format!("persona-core-typegen-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&scratch);
        write_swift(&scratch.join("swift"), &registry);
        let fresh_swift = generated_swift(&scratch.join("swift"));
        let _ = std::fs::remove_dir_all(&scratch);
        if fresh_swift != generated_swift(&swift_root) {
            eprintln!("persona-core-typegen: codecs are out of date; run `cargo run -p persona-core-typegen`");
            std::process::exit(1);
        }
        println!("persona-core-typegen: Swift codecs up to date");
        return;
    }
    for dir in ["Sources/PersonaCoreWire", "Sources/Serde"] {
        let _ = std::fs::remove_dir_all(swift_root.join(dir));
    }
    write_swift(&swift_root, &registry);
}
