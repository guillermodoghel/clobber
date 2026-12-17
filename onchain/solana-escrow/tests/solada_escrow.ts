import * as anchor from "@coral-xyz/anchor";
import { PublicKey, Keypair, SystemProgram, LAMPORTS_PER_SOL } from "@solana/web3.js";
import { assert, expect } from "chai";
import {
  Fields,
  CHAIN_SOLANA,
  CHAIN_CARDANO,
  encodeMessage,
  payoutArgs,
  ed25519VerifyIx,
  signWithSeed,
  escrowPda,
  vaultPda,
  redeemedPda,
  VECTOR,
} from "./attest";

describe("solada solana escrow", () => {
  const provider = anchor.AnchorProvider.env();
  anchor.setProvider(provider);
  const program = anchor.workspace.SoladaEscrow as anchor.Program<any>;
  const connection = provider.connection;

  // A cell key for the dynamic tests (distinct from the frozen Go vector's key).
  const cellSeed = Buffer.alloc(32, 0x09);
  const cellPub = signWithSeed(cellSeed, Buffer.from("x")).publicKey;

  async function airdrop(pk: PublicKey, lamports: number) {
    const sig = await connection.requestAirdrop(pk, lamports);
    const bh = await connection.getLatestBlockhash();
    await connection.confirmTransaction({ signature: sig, ...bh }, "confirmed");
  }

  async function initEscrow(
    cellPubkey: Buffer,
    chainTag = CHAIN_SOLANA
  ): Promise<{ authority: Keypair; escrow: PublicKey; vault: PublicKey }> {
    const authority = Keypair.generate();
    await airdrop(authority.publicKey, 5 * LAMPORTS_PER_SOL);
    const [escrow] = escrowPda(program.programId, authority.publicKey);
    const [vault] = vaultPda(program.programId, escrow);
    await program.methods
      .initialize([...cellPubkey], chainTag)
      .accountsStrict({
        escrow,
        vault,
        authority: authority.publicKey,
        systemProgram: SystemProgram.programId,
      })
      .signers([authority])
      .rpc();
    return { authority, escrow, vault };
  }

  async function fund(escrow: PublicKey, vault: PublicKey, lamports: number) {
    await program.methods
      .fund(new anchor.BN(lamports))
      .accountsStrict({
        escrow,
        vault,
        funder: provider.wallet.publicKey,
        systemProgram: SystemProgram.programId,
      })
      .rpc();
  }

  // sendPayout composes the ed25519 verify instruction and the payout, letting a
  // test decouple the signed message from the reconstructed one to probe the
  // binding. By default everything is consistent (the happy path).
  async function sendPayout(opts: {
    escrow: PublicKey;
    vault: PublicKey;
    fields: Fields;
    recipient: PublicKey;
    edPubkey: Buffer;
    edMessage: Buffer;
    edSignature: Buffer;
    argSignature?: Buffer;
  }) {
    const [redeemed] = redeemedPda(program.programId, opts.escrow, opts.fields.swapId);
    const edIx = ed25519VerifyIx(opts.edPubkey, opts.edMessage, opts.edSignature);
    return program.methods
      .payout(payoutArgs(opts.fields), [...(opts.argSignature ?? opts.edSignature)])
      .accountsStrict({
        escrow: opts.escrow,
        vault: opts.vault,
        recipient: opts.recipient,
        redeemed,
        payer: provider.wallet.publicKey,
        instructionsSysvar: anchor.web3.SYSVAR_INSTRUCTIONS_PUBKEY,
        systemProgram: SystemProgram.programId,
      })
      .preInstructions([edIx])
      .rpc();
  }

  // signedFieldsFor builds an attestation to `recipient` for `amount`, signs it
  // with the dynamic cell key, and returns everything sendPayout needs for the
  // consistent (valid) case.
  function signedFieldsFor(
    swapId: string,
    recipient: PublicKey,
    amount: bigint,
    chain = CHAIN_SOLANA,
    expiry = 4_102_444_800n
  ) {
    const fields: Fields = {
      cellId: "sandbox-1",
      market: "SOL-ADA",
      swapId,
      chain,
      recipient: recipient.toBuffer(),
      currency: "SOL",
      amountMinor: amount,
      settleSeq: 7n,
      issuedAt: 1_700_000_000n,
      expiry,
    };
    const message = encodeMessage(fields);
    const { publicKey, signature } = signWithSeed(cellSeed, message);
    return { fields, message, publicKey, signature };
  }

  it("encodeMessage matches the frozen Go vector byte for byte", () => {
    const fields: Fields = {
      cellId: VECTOR.cellId,
      market: VECTOR.market,
      swapId: VECTOR.swapId,
      chain: CHAIN_SOLANA,
      recipient: Buffer.from(VECTOR.recipientHex, "hex"),
      currency: VECTOR.currency,
      amountMinor: VECTOR.amountMinor,
      settleSeq: VECTOR.settleSeq,
      issuedAt: VECTOR.issuedAt,
      expiry: VECTOR.expiry,
    };
    assert.equal(encodeMessage(fields).toString("hex"), VECTOR.messageHex);
  });

  it("initialize pins the cell pubkey and chain tag", async () => {
    const { escrow } = await initEscrow(cellPub);
    const state = await program.account.escrowState.fetch(escrow);
    assert.deepEqual(Buffer.from(state.cellPubkey).toString("hex"), cellPub.toString("hex"));
    assert.equal(state.chainTag, CHAIN_SOLANA);
  });

  it("initialize rejects a non-Solana chain tag", async () => {
    const authority = Keypair.generate();
    await airdrop(authority.publicKey, 2 * LAMPORTS_PER_SOL);
    const [escrow] = escrowPda(program.programId, authority.publicKey);
    const [vault] = vaultPda(program.programId, escrow);
    try {
      await program.methods
        .initialize([...cellPub], CHAIN_CARDANO)
        .accountsStrict({
          escrow,
          vault,
          authority: authority.publicKey,
          systemProgram: SystemProgram.programId,
        })
        .signers([authority])
        .rpc();
      assert.fail("expected WrongChainTag");
    } catch (err: any) {
      expect(err.toString()).to.match(/WrongChainTag|chain_tag/);
    }
  });

  it("fund moves lamports into the vault", async () => {
    const { escrow, vault } = await initEscrow(cellPub);
    const before = await connection.getBalance(vault);
    await fund(escrow, vault, 2 * LAMPORTS_PER_SOL);
    const after = await connection.getBalance(vault);
    assert.equal(after - before, 2 * LAMPORTS_PER_SOL);
  });

  it("payout transfers to the recipient and marks the swap redeemed", async () => {
    const { escrow, vault } = await initEscrow(cellPub);
    await fund(escrow, vault, 3 * LAMPORTS_PER_SOL);
    const recipient = Keypair.generate().publicKey;
    const amount = BigInt(1 * LAMPORTS_PER_SOL);
    const s = signedFieldsFor("swap-pay-1", recipient, amount);

    await sendPayout({
      escrow,
      vault,
      fields: s.fields,
      recipient,
      edPubkey: s.publicKey,
      edMessage: s.message,
      edSignature: s.signature,
    });

    assert.equal(await connection.getBalance(recipient), Number(amount));
    const [redeemed] = redeemedPda(program.programId, escrow, "swap-pay-1");
    const mark = await program.account.redeemed.fetch(redeemed);
    assert.equal(mark.settleSeq.toString(), "7");
  });

  it("rejects a replayed attestation", async () => {
    const { escrow, vault } = await initEscrow(cellPub);
    await fund(escrow, vault, 3 * LAMPORTS_PER_SOL);
    const recipient = Keypair.generate().publicKey;
    const amount = BigInt(1 * LAMPORTS_PER_SOL);
    const s = signedFieldsFor("swap-replay-1", recipient, amount);

    await sendPayout({
      escrow,
      vault,
      fields: s.fields,
      recipient,
      edPubkey: s.publicKey,
      edMessage: s.message,
      edSignature: s.signature,
    });

    try {
      await sendPayout({
        escrow,
        vault,
        fields: s.fields,
        recipient,
        edPubkey: s.publicKey,
        edMessage: s.message,
        edSignature: s.signature,
      });
      assert.fail("expected replay to be refused");
    } catch (err: any) {
      // The redeemed PDA already exists: account init fails.
      expect(err.toString()).to.match(/already in use|custom program error|0x0/i);
    }
    // The recipient was paid exactly once.
    assert.equal(await connection.getBalance(recipient), Number(amount));
  });

  it("rejects a wrong-chain attestation", async () => {
    const { escrow, vault } = await initEscrow(cellPub);
    await fund(escrow, vault, 3 * LAMPORTS_PER_SOL);
    const recipient = Keypair.generate().publicKey;
    const amount = BigInt(1 * LAMPORTS_PER_SOL);
    // A genuine Cardano-chain attestation (chain = 2), correctly signed.
    const s = signedFieldsFor("swap-wrongchain-1", recipient, amount, CHAIN_CARDANO);

    try {
      await sendPayout({
        escrow,
        vault,
        fields: s.fields,
        recipient,
        edPubkey: s.publicKey,
        edMessage: s.message,
        edSignature: s.signature,
      });
      assert.fail("expected WrongChain");
    } catch (err: any) {
      expect(err.toString()).to.match(/WrongChain/);
    }
  });

  it("rejects an expired attestation", async () => {
    const { escrow, vault } = await initEscrow(cellPub);
    await fund(escrow, vault, 3 * LAMPORTS_PER_SOL);
    const recipient = Keypair.generate().publicKey;
    const amount = BigInt(1 * LAMPORTS_PER_SOL);
    // Expiry in the past.
    const s = signedFieldsFor("swap-expired-1", recipient, amount, CHAIN_SOLANA, 1_000_000_000n);

    try {
      await sendPayout({
        escrow,
        vault,
        fields: s.fields,
        recipient,
        edPubkey: s.publicKey,
        edMessage: s.message,
        edSignature: s.signature,
      });
      assert.fail("expected Expired");
    } catch (err: any) {
      expect(err.toString()).to.match(/Expired/);
    }
  });

  it("rejects a tampered signature (native ed25519 verify fails)", async () => {
    const { escrow, vault } = await initEscrow(cellPub);
    await fund(escrow, vault, 3 * LAMPORTS_PER_SOL);
    const recipient = Keypair.generate().publicKey;
    const amount = BigInt(1 * LAMPORTS_PER_SOL);
    const s = signedFieldsFor("swap-tampered-1", recipient, amount);
    const badSig = Buffer.from(s.signature);
    badSig[0] ^= 0xff;

    try {
      await sendPayout({
        escrow,
        vault,
        fields: s.fields,
        recipient,
        edPubkey: s.publicKey,
        edMessage: s.message,
        edSignature: badSig,
      });
      assert.fail("expected the ed25519 program to reject the signature");
    } catch (err: any) {
      // The transaction is rejected while processing the ed25519 instruction.
      assert.ok(err, "transaction should fail");
    }
    assert.equal(await connection.getBalance(recipient), 0);
  });

  it("rejects a payout to the wrong recipient (signature does not cover it)", async () => {
    const { escrow, vault } = await initEscrow(cellPub);
    await fund(escrow, vault, 3 * LAMPORTS_PER_SOL);
    const signedRecipient = Keypair.generate().publicKey;
    const attackerRecipient = Keypair.generate().publicKey;
    const amount = BigInt(1 * LAMPORTS_PER_SOL);
    // Cell signed a payout to signedRecipient; the operator tries attackerRecipient.
    const s = signedFieldsFor("swap-wrongrecip-1", signedRecipient, amount);

    try {
      await sendPayout({
        escrow,
        vault,
        fields: s.fields, // still names signedRecipient in swapId etc, but...
        recipient: attackerRecipient, // reconstruction now uses this key
        edPubkey: s.publicKey,
        edMessage: s.message,
        edSignature: s.signature,
      });
      assert.fail("expected the message binding to reject the swapped recipient");
    } catch (err: any) {
      expect(err.toString()).to.match(/MissingEd25519Verify/);
    }
    assert.equal(await connection.getBalance(attackerRecipient), 0);
  });

  it("rejects a payout for the wrong amount (signature does not cover it)", async () => {
    const { escrow, vault } = await initEscrow(cellPub);
    await fund(escrow, vault, 3 * LAMPORTS_PER_SOL);
    const recipient = Keypair.generate().publicKey;
    const signedAmount = BigInt(1 * LAMPORTS_PER_SOL);
    const s = signedFieldsFor("swap-wrongamt-1", recipient, signedAmount);
    // Operator inflates the amount in the args; reconstruction diverges from the
    // signed message and the ed25519 binding fails.
    const inflated: Fields = { ...s.fields, amountMinor: signedAmount * 2n };

    try {
      await sendPayout({
        escrow,
        vault,
        fields: inflated,
        recipient,
        edPubkey: s.publicKey,
        edMessage: s.message,
        edSignature: s.signature,
      });
      assert.fail("expected the amount binding to reject the inflated payout");
    } catch (err: any) {
      expect(err.toString()).to.match(/MissingEd25519Verify/);
    }
    assert.equal(await connection.getBalance(recipient), 0);
  });

  it("accepts the frozen Go attestation vector", async () => {
    // An escrow initialized with the vector's cell key must accept the exact
    // message bytes and signature that solada/attest produced in Go. This is the
    // cross-language proof: Go signs, the Rust program verifies, same bytes.
    const cellPubkey = Buffer.from(VECTOR.cellPubHex, "hex");
    const { escrow, vault } = await initEscrow(cellPubkey);
    await fund(escrow, vault, 3 * LAMPORTS_PER_SOL);

    const recipient = new PublicKey(Buffer.from(VECTOR.recipientHex, "hex"));
    const message = Buffer.from(VECTOR.messageHex, "hex");
    const signature = Buffer.from(VECTOR.signatureHex, "hex");
    const fields: Fields = {
      cellId: VECTOR.cellId,
      market: VECTOR.market,
      swapId: VECTOR.swapId,
      chain: CHAIN_SOLANA,
      recipient: recipient.toBuffer(),
      currency: VECTOR.currency,
      amountMinor: VECTOR.amountMinor,
      settleSeq: VECTOR.settleSeq,
      issuedAt: VECTOR.issuedAt,
      expiry: VECTOR.expiry,
    };

    const before = await connection.getBalance(recipient);
    await sendPayout({
      escrow,
      vault,
      fields,
      recipient,
      edPubkey: cellPubkey,
      edMessage: message,
      edSignature: signature,
    });
    const after = await connection.getBalance(recipient);
    assert.equal(after - before, Number(VECTOR.amountMinor));
  });
});
