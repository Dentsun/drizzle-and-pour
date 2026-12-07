// SPDX-License-Identifier: Apache-2.0
pragma solidity ^0.8.20;

import {MockUSDC} from "../src/MockUSDC.sol";

// Only the two cheatcodes the script needs, so it builds without forge-std (CI has no submodule checkout).
interface ScriptVm {
    function startBroadcast() external;
    function stopBroadcast() external;
}

/// @notice Deploys MockUSDC from the sender given to `forge script`. Never run it against a public chain.
contract DeployMockUSDC {
    ScriptVm private constant VM = ScriptVm(address(uint160(uint256(keccak256("hevm cheat code")))));

    function run() external {
        VM.startBroadcast();
        new MockUSDC();
        VM.stopBroadcast();
    }
}
