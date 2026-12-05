// SPDX-License-Identifier: Apache-2.0
//! Sluice route-selection primitives.
//!
//! This crate is intentionally self-contained: it must never depend on any
//! other workspace crate. It owns the reusable building blocks behind a
//! route selector: the circuit-breaker state machine, EWMA updates, rendezvous
//! scoring, and deterministic weighted sampling without replacement.
//!
//! Scoring policy, plan rules, storage and configuration stay in the gateway.

pub mod breaker;
pub mod ewma;
pub mod rendezvous;
pub mod sampling;
