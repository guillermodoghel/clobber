//! Solada v2 non-custodial Solana escrow.
//!
//! The escrow holds native SOL and releases it ONLY when shown a valid
//! attestation signed by the cell's ed25519 key. The bytes the cell signs are
//! the canonical attestation encoding pinned in docs/solada-v2-build-spec.md and
//! reproduced, in exactly one place, by the `solada_message_codec` crate. The
//! operator can neither pay an address the cell did not name nor an amount it did
//! not attest, and can never pay the same swap id twice.
//!
//! ## How ed25519 is verified on Solana
//!
//! Solana has no cheap in-program syscall to verify an arbitrary ed25519
//! signature. The standard, audited pattern is instruction introspection: the
//! transaction carries a second instruction to the Ed25519 native program
//! (`Ed25519SigVerify111111111111111111111111111`), which verifies the signature
//! as part of transaction processing and fails the whole transaction if it does
//! not check out. This `payout` instruction then reads that sibling instruction
//! back through the Instructions sysvar and binds it: it asserts the Ed25519
//! instruction verified OUR cell public key over OUR reconstructed message with
//! the signature we were handed. A match means a cell signature over our exact
//! bytes, with no syscall of our own.
//!
//! This splits the attestation across two instructions in the transaction (the
//! Ed25519 verify plus this payout), which is a transaction SHAPE change, not a
//! byte-format change: the signed message is identical to `attest.Encode`. The
//! Go client composes both instructions; see onchain/solana-escrow/README.md and
//! the client package.
//!
//! ## Anti-replay
//!
//! Each paid swap id gets a `Redeemed` PDA seeded by
//! `[b"redeemed", escrow, sha256(swap_id)]`, created with `init` inside `payout`.
//! Creating the same PDA twice fails at the account-init step, so a replayed
//! attestation is refused on chain before any transfer. A payout that fails a
//! later check (bad signature, expiry, wrong chain) rolls the whole transaction
//! back, including the marker, so only a fully successful payout marks a swap
//! redeemed.

use anchor_lang::prelude::*;
use anchor_lang::solana_program::sysvar::instructions::{
    load_current_index_checked, load_instruction_at_checked,
};
use anchor_lang::system_program;

declare_id!("BkkKf3ZhUNQe9F9jWsqzwBmVpWDyumcuT8U6HwFgxY4S");

#[program]
pub mod solada_escrow {
    use super::*;

    /// Creates the escrow state PDA, pinning it to one cell public key and one
    /// admin authority. `chain_tag` must be the Solana wire value (1); the
    /// escrow refuses any attestation for another chain.
    pub fn initialize(
        ctx: Context<Initialize>,
        cell_pubkey: [u8; 32],
        chain_tag: u8,
    ) -> Result<()> {
        require!(
            chain_tag == solada_message_codec::CHAIN_SOLANA,
            EscrowError::WrongChainTag
        );
        let escrow = &mut ctx.accounts.escrow;
        escrow.cell_pubkey = cell_pubkey;
        escrow.authority = ctx.accounts.authority.key();
        escrow.chain_tag = chain_tag;
        escrow.bump = ctx.bumps.escrow;
        escrow.vault_bump = ctx.bumps.vault;
        Ok(())
    }

    /// Moves lamports from the funder into the escrow's vault PDA. The sweeper
    /// calls this; anyone may add funds, none of them can take funds out.
    pub fn fund(ctx: Context<Fund>, amount: u64) -> Result<()> {
        let cpi = CpiContext::new(
            ctx.accounts.system_program.to_account_info(),
            system_program::Transfer {
                from: ctx.accounts.funder.to_account_info(),
                to: ctx.accounts.vault.to_account_info(),
            },
        );
        system_program::transfer(cpi, amount)?;
        Ok(())
    }

    /// Releases `amount_minor` lamports to `recipient` against a cell-signed
    /// attestation. See the module docs for the verification model.
    ///
    /// The recipient bytes in the signed message are the recipient ACCOUNT's key
    /// (32 bytes): the destination is bound into the signature, so changing the
    /// recipient account, or `amount_minor`, breaks the message match and the
    /// payout is refused.
    pub fn payout(ctx: Context<Payout>, args: PayoutArgs, signature: [u8; 64]) -> Result<()> {
        let escrow = &ctx.accounts.escrow;

        // The attestation must be for this escrow's chain (Solana = 1).
        require!(args.chain == escrow.chain_tag, EscrowError::WrongChain);
        require!(
            args.chain == solada_message_codec::CHAIN_SOLANA,
            EscrowError::WrongChain
        );

        // Reconstruct the exact bytes the cell signed, binding the recipient
        // account key as the recipient field.
        let recipient_key = ctx.accounts.recipient.key();
        let fields = solada_message_codec::AttestationFields {
            cell_id: &args.cell_id,
            market: &args.market,
            swap_id: &args.swap_id,
            chain: args.chain,
            recipient: recipient_key.as_ref(),
            currency: &args.currency,
            amount_minor: args.amount_minor,
            settle_seq: args.settle_seq,
            issued_at: args.issued_at,
            expiry: args.expiry,
        };
        let message = solada_message_codec::encode_message(&fields)
            .map_err(|_| error!(EscrowError::FieldTooLong))?;

        // Bind the sibling Ed25519 verify instruction: our cell key, our message,
        // our signature. The native program already checked the signature; this
        // ties that check to this escrow and this exact payout.
        verify_ed25519_present(
            &ctx.accounts.instructions_sysvar.to_account_info(),
            &escrow.cell_pubkey,
            &message,
            &signature,
        )?;

        // The attestation must not have expired.
        let now = Clock::get()?.unix_timestamp;
        require!(now < args.expiry, EscrowError::Expired);

        // The redeemed marker was created by `init` during account validation; a
        // replay never reaches here. Record the settle seq for the audit trail.
        let redeemed = &mut ctx.accounts.redeemed;
        redeemed.settle_seq = args.settle_seq;
        redeemed.bump = ctx.bumps.redeemed;

        // Pay the recipient from the vault PDA, which signs via its seeds. The
        // signer seeds are bound to a `let` so the outer slice reference outlives
        // the CpiContext call rather than being freed at the end of the statement.
        let escrow_key = escrow.key();
        let vault_seeds: &[&[u8]] = &[b"vault", escrow_key.as_ref(), &[escrow.vault_bump]];
        let signer_seeds: &[&[&[u8]]] = &[vault_seeds];
        let cpi = CpiContext::new_with_signer(
            ctx.accounts.system_program.to_account_info(),
            system_program::Transfer {
                from: ctx.accounts.vault.to_account_info(),
                to: ctx.accounts.recipient.to_account_info(),
            },
            signer_seeds,
        );
        system_program::transfer(cpi, args.amount_minor)?;
        Ok(())
    }
}

/// Scans the transaction's instructions that precede the current one for an
/// Ed25519 native-program verify that binds exactly `cell_pubkey`, `message` and
/// `signature`. Scanning (rather than demanding a fixed position) tolerates
/// compute-budget or other instructions placed before it. Returns an error if
/// no such instruction is present.
fn verify_ed25519_present(
    instructions_sysvar: &AccountInfo,
    cell_pubkey: &[u8; 32],
    message: &[u8],
    signature: &[u8; 64],
) -> Result<()> {
    let current = load_current_index_checked(instructions_sysvar)? as usize;
    let ed25519_id = anchor_lang::solana_program::ed25519_program::ID;
    for i in 0..current {
        let ix = load_instruction_at_checked(i, instructions_sysvar)?;
        if ix.program_id != ed25519_id {
            continue;
        }
        let parsed = match solada_message_codec::parse_ed25519_verify(&ix.data) {
            Ok(p) => p,
            Err(_) => continue,
        };
        if &parsed.public_key == cell_pubkey
            && parsed.message == message
            && &parsed.signature == signature
        {
            return Ok(());
        }
    }
    Err(error!(EscrowError::MissingEd25519Verify))
}

/// The fields the client hands `payout`, mirroring the signed attestation minus
/// the two constants (version, domain) the program supplies, and minus the
/// recipient, which is taken from the recipient account so the signature binds
/// the destination. `signature` is a separate argument.
#[derive(AnchorSerialize, AnchorDeserialize, Clone, Debug)]
pub struct PayoutArgs {
    pub cell_id: String,
    pub market: String,
    pub swap_id: String,
    pub chain: u8,
    pub currency: String,
    pub amount_minor: u64,
    pub settle_seq: u64,
    pub issued_at: i64,
    pub expiry: i64,
}

/// Escrow state, one per (authority) PDA. Pins the cell key and the chain tag.
#[account]
#[derive(InitSpace)]
pub struct EscrowState {
    pub cell_pubkey: [u8; 32],
    pub authority: Pubkey,
    pub chain_tag: u8,
    pub bump: u8,
    pub vault_bump: u8,
}

/// Anti-replay marker. Its existence is the "redeemed" bit; the settle seq is
/// kept for the audit trail.
#[account]
#[derive(InitSpace)]
pub struct Redeemed {
    pub settle_seq: u64,
    pub bump: u8,
}

#[derive(Accounts)]
pub struct Initialize<'info> {
    #[account(
        init,
        payer = authority,
        space = 8 + EscrowState::INIT_SPACE,
        seeds = [b"escrow", authority.key().as_ref()],
        bump
    )]
    pub escrow: Account<'info, EscrowState>,

    /// CHECK: system-owned vault PDA that only ever holds lamports. It is fully
    /// constrained by its seeds; no data is read or written, so it is unchecked.
    #[account(
        seeds = [b"vault", escrow.key().as_ref()],
        bump
    )]
    pub vault: SystemAccount<'info>,

    #[account(mut)]
    pub authority: Signer<'info>,

    pub system_program: Program<'info, System>,
}

#[derive(Accounts)]
pub struct Fund<'info> {
    #[account(
        seeds = [b"escrow", escrow.authority.as_ref()],
        bump = escrow.bump
    )]
    pub escrow: Account<'info, EscrowState>,

    #[account(
        mut,
        seeds = [b"vault", escrow.key().as_ref()],
        bump = escrow.vault_bump
    )]
    pub vault: SystemAccount<'info>,

    #[account(mut)]
    pub funder: Signer<'info>,

    pub system_program: Program<'info, System>,
}

#[derive(Accounts)]
#[instruction(args: PayoutArgs)]
pub struct Payout<'info> {
    #[account(
        seeds = [b"escrow", escrow.authority.as_ref()],
        bump = escrow.bump
    )]
    pub escrow: Account<'info, EscrowState>,

    #[account(
        mut,
        seeds = [b"vault", escrow.key().as_ref()],
        bump = escrow.vault_bump
    )]
    pub vault: SystemAccount<'info>,

    /// CHECK: the payout destination. Its key is folded into the signed message,
    /// so the cell's signature is what authorizes this exact recipient; the
    /// program itself imposes no further constraint on it.
    #[account(mut)]
    pub recipient: UncheckedAccount<'info>,

    /// The anti-replay marker. `init` here is the whole mechanism: a second
    /// payout for the same swap id fails to create it and the transaction aborts.
    #[account(
        init,
        payer = payer,
        space = 8 + Redeemed::INIT_SPACE,
        seeds = [b"redeemed", escrow.key().as_ref(), &anchor_lang::solana_program::hash::hash(args.swap_id.as_bytes()).to_bytes()],
        bump
    )]
    pub redeemed: Account<'info, Redeemed>,

    #[account(mut)]
    pub payer: Signer<'info>,

    /// CHECK: address-constrained to the Instructions sysvar; read only through
    /// the introspection helpers, never deserialized as data.
    #[account(address = anchor_lang::solana_program::sysvar::instructions::ID)]
    pub instructions_sysvar: UncheckedAccount<'info>,

    pub system_program: Program<'info, System>,
}

#[error_code]
pub enum EscrowError {
    #[msg("chain_tag must be the Solana wire value 1")]
    WrongChainTag,
    #[msg("attestation chain does not match this escrow")]
    WrongChain,
    #[msg("a variable attestation field exceeds its 2-byte length prefix")]
    FieldTooLong,
    #[msg("no matching Ed25519 verify instruction accompanies this payout")]
    MissingEd25519Verify,
    #[msg("attestation has expired")]
    Expired,
}
