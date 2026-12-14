// Adapted from tursom/turntf-rs 0bb35dc (MIT).
fn main() {
    println!("cargo:rerun-if-changed=proto/client.proto");
    let protoc = protoc_bin_vendored::protoc_bin_path().expect("vendored protoc");
    prost_build::Config::new()
        .protoc_executable(protoc)
        .compile_protos(&["proto/client.proto"], &["proto"])
        .expect("compile client proto");
}
