fn main() -> std::io::Result<()> {
    println!("cargo:rerun-if-changed=proto/tunnel.proto");
    prost_build::Config::new()
        .protoc_executable(protoc_bin_vendored::protoc_bin_path().expect("vendored protoc"))
        .compile_protos(&["proto/tunnel.proto"], &["proto"])
}
