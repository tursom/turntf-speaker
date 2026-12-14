use prost::Message;
use turntf_port_forward::proto::{tunnel_envelope::Body, *};
use turntf_port_forward::{
    decode_packet_frame, encode_packet_frame, PACKET_MAGIC, PROTOCOL_VERSION,
};

#[test]
fn matches_go_packet_frames_byte_for_byte() {
    let session = SessionRef {
        serving_node_id: 4096,
        session_id: "sess-1".into(),
    };
    for (hex, source_session, body) in [
        (
            include_str!("testdata/open.hex"),
            Some(session.clone()),
            Body::OpenRequest(OpenRequest {
                rule: "audio".into(),
                network: Network::Udp.into(),
                source_session: Some(session.clone()),
            }),
        ),
        (
            include_str!("testdata/accepted.hex"),
            None,
            Body::OpenResponse(OpenResponse {
                accepted: true,
                ..Default::default()
            }),
        ),
        (
            include_str!("testdata/data.hex"),
            Some(session.clone()),
            Body::Data(Data {
                payload: vec![0x80, 0x60, 0, 0xff],
            }),
        ),
        (
            include_str!("testdata/half.hex"),
            None,
            Body::HalfClose(HalfClose {}),
        ),
        (
            include_str!("testdata/close.hex"),
            Some(session),
            Body::Close(Close {
                code: "idle_timeout".into(),
            }),
        ),
    ] {
        let bytes: Vec<u8> = (0..hex.trim().len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&hex[i..i + 2], 16).unwrap())
            .collect();
        let env = TunnelEnvelope {
            protocol_version: PROTOCOL_VERSION.into(),
            association_id: b"0123456789abcdef".to_vec(),
            source_session,
            body: Some(body),
        };
        assert_eq!(decode_packet_frame(&bytes).unwrap(), env);
        assert_eq!(encode_packet_frame(env).unwrap(), bytes);
    }
}

#[test]
fn rejects_non_tunnel_truncated_wrong_version_and_missing_body() {
    for bad in [b"{}".as_slice(), &PACKET_MAGIC, b"\0TPF\x01\x0a\x70"] {
        assert!(decode_packet_frame(bad).is_err());
    }
    for bad in [
        TunnelEnvelope {
            protocol_version: PROTOCOL_VERSION.into(),
            ..Default::default()
        },
        TunnelEnvelope {
            protocol_version: "v2".into(),
            body: Some(Body::Data(Data::default())),
            ..Default::default()
        },
    ] {
        let mut bytes = PACKET_MAGIC.to_vec();
        bad.encode(&mut bytes).unwrap();
        assert!(decode_packet_frame(&bytes).is_err());
        assert!(encode_packet_frame(bad).is_err());
    }
}
