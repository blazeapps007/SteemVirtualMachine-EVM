// SPDX-License-Identifier: MIT
pragma solidity ^0.8.28;

/// @title Net flow over the last 24 hours, in hourly steps.
/// Sums the current hour and the 24 before it, so the window is 24 to 25 hours: never shorter than a day.
library RollingNet {
    struct Window {
        mapping(uint256 hour => int256) net;
    }

    function add(Window storage w, int256 amount) internal {
        w.net[block.timestamp / 1 hours] += amount;
    }

    function sum(Window storage w) internal view returns (int256 total) {
        uint256 h = block.timestamp / 1 hours;
        for (uint256 i; i <= 24; ++i) {
            total += w.net[h - i];
        }
    }
}
