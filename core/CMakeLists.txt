# Native build of the rate core, used for the C++ tests.
#
# The Go binary does not link this build: cgo compiles the same *.cpp files in
# this directory directly (see core.go). Keep the flags here and the
# "#cgo CXXFLAGS" line in core.go in step.
cmake_minimum_required(VERSION 3.20)
project(netload_core LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)

if(NOT CMAKE_BUILD_TYPE)
  set(CMAKE_BUILD_TYPE RelWithDebInfo)
endif()

# Only top-level *.cpp files are library sources, matching what cgo compiles.
file(GLOB NETLOAD_CORE_SOURCES CONFIGURE_DEPENDS "${CMAKE_CURRENT_SOURCE_DIR}/*.cpp")

add_library(netload_core STATIC ${NETLOAD_CORE_SOURCES})
target_include_directories(netload_core PUBLIC "${CMAKE_CURRENT_SOURCE_DIR}")
# Exceptions must never cross the C ABI into Go, so the core is built without them.
target_compile_options(netload_core PRIVATE -Wall -Wextra -Wpedantic -fno-exceptions -fno-rtti)

include(CTest)
if(BUILD_TESTING)
  # One executable per tests/*_test.cpp.
  file(GLOB NETLOAD_CORE_TESTS CONFIGURE_DEPENDS "${CMAKE_CURRENT_SOURCE_DIR}/tests/*_test.cpp")
  foreach(test_source ${NETLOAD_CORE_TESTS})
    get_filename_component(test_name ${test_source} NAME_WE)
    add_executable(${test_name} ${test_source})
    target_link_libraries(${test_name} PRIVATE netload_core)
    target_compile_options(${test_name} PRIVATE -Wall -Wextra -Wpedantic)
    # Recorded controller traces for replay_test.
    target_compile_definitions(${test_name} PRIVATE
      NL_TEST_DATA_DIR="${CMAKE_CURRENT_SOURCE_DIR}/tests/data")
    add_test(NAME ${test_name} COMMAND ${test_name})
  endforeach()
endif()
