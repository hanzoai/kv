cmake_minimum_required(VERSION 3.20)

project(hanzo_kv VERSION 9.23.2 LANGUAGES C CXX)

include(GNUInstallDirs)

add_library(hanzo_kv INTERFACE)
add_library(hanzo::kv ALIAS hanzo_kv)

target_include_directories(hanzo_kv
    INTERFACE
        $<BUILD_INTERFACE:${CMAKE_CURRENT_SOURCE_DIR}/include>
        $<INSTALL_INTERFACE:${CMAKE_INSTALL_INCLUDEDIR}>
)

target_compile_features(hanzo_kv INTERFACE c_std_99)

install(
    FILES "${CMAKE_CURRENT_SOURCE_DIR}/include/hanzo_kv.h"
    DESTINATION "${CMAKE_INSTALL_INCLUDEDIR}"
)

install(
    TARGETS hanzo_kv
    EXPORT hanzo_kvTargets
)

install(
    EXPORT hanzo_kvTargets
    NAMESPACE hanzo::
    DESTINATION "${CMAKE_INSTALL_LIBDIR}/cmake/hanzo_kv"
)
